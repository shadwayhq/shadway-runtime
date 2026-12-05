package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ledger"
)

var wpNow = time.Date(2026, 9, 14, 13, 0, 0, 0, time.UTC)

// executed records one action through the reducer exactly as the loop does:
// append to history, then reduce.
func executed(st *State, wake, idx int, action shadway.Action, decision shadway.Decision, result *shadway.Result) string {
	id := actionEventID("t", wake, idx, "execution")
	kind := EventActionExecuted
	if result == nil {
		kind = EventActionDenied
	}
	ev := Event{ID: id, Kind: kind, Wake: wake, Action: action, Decision: decision, Result: result}
	st.History = append(st.History, ev)
	reduce(st, ev)
	return id
}

func reconciled(st *State, wake, idx int, action shadway.Action, status shadway.ObservationStatus, output map[string]any) string {
	id := actionEventID("t", wake, idx, "reconciliation")
	obs := shadway.Observation{Status: status, Output: output}
	if err := applyObservation(st, action, obs, wpNow, id); err != nil {
		panic(err)
	}
	ev := Event{ID: id, Kind: EventActionReconciled, Wake: wake, Action: action, Observation: &obs}
	st.History = append(st.History, ev)
	reduce(st, ev)
	return id
}

var (
	allowed = shadway.Decision{Verdict: shadway.Allow, MandateVersion: 1}
	okRes   = &shadway.Result{OK: true}
)

func send(to string) shadway.Action {
	return shadway.Action{
		Name: "mailbox.send", Effect: shadway.EffectWrite, RepeatIdentity: []string{"to"},
		Params: map[string]any{"to": []any{to}, "subject": "Invoice", "body": "Please pay."},
	}
}

func withPlan(st *State, titles ...string) {
	var specs []PlanItemSpec
	for _, t := range titles {
		specs = append(specs, PlanItemSpec{Title: t})
	}
	applyPlanUpdate(st, PlanUpdate{Add: specs}, 0, wpNow)
}

func TestFingerprintRespectsCapabilityIdentity(t *testing.T) {
	t.Parallel()
	pay := func(amount int) shadway.Action {
		return shadway.Action{Name: "payments.send", Params: map[string]any{"to": "acct_1", "amount_minor": amount}}
	}
	if Fingerprint(pay(100)) == Fingerprint(pay(101)) {
		t.Fatal("two payments that differ in amount must never be the same attempt")
	}
	if Fingerprint(pay(100)) != Fingerprint(pay(100)) {
		t.Fatal("identical actions must fingerprint identically")
	}

	a := send("AP@acme.example ")
	b := send("ap@acme.example")
	b.Params["subject"] = "Re: Invoice, corrected"
	if Fingerprint(a) != Fingerprint(b) {
		t.Fatal("a resend to the same recipient is the same attempt whatever its subject or case")
	}
	if Fingerprint(send("ap@acme.example")) == Fingerprint(send("jane@acme.example")) {
		t.Fatal("different recipients must be different attempts")
	}
}

func TestReduceKeepsTransportAndEffectSeparate(t *testing.T) {
	t.Parallel()
	var st State
	withPlan(&st, "Send the invoice")
	action := send("ap@acme.example")
	executed(&st, 1, 0, action, allowed, okRes)
	reconciled(&st, 1, 0, action, shadway.ObservationRefuted, map[string]any{"delivery": "bounced"})

	if len(st.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1", len(st.Attempts))
	}
	at := st.Attempts[0]
	if at.Transport != TransportOK {
		t.Errorf("transport = %q, want ok: reconciliation must not overwrite what the channel said", at.Transport)
	}
	if at.Effect != EffectRefuted || at.RetryClass != shadway.RecoveryVerificationRefute {
		t.Errorf("effect = %q, retry = %q; want refuted, verification_refuted", at.Effect, at.RetryClass)
	}
	if at.ItemID != "wi_1" {
		t.Errorf("item = %q, want the active item wi_1", at.ItemID)
	}
	if !at.failed() {
		t.Error("a refuted effect belongs on the do-not-repeat list")
	}
}

func TestReduceFoldsRepeatsAndSplitsOnJudgment(t *testing.T) {
	t.Parallel()
	var st State
	poll := shadway.Action{Name: "billing.get_invoice", Effect: shadway.EffectRead, Params: map[string]any{"invoice_id": "INV-1"}}
	for wake := range 3 {
		executed(&st, wake, 0, poll, allowed, okRes)
	}
	if len(st.Attempts) != 1 || st.Attempts[0].Count != 3 {
		t.Fatalf("attempts = %+v, want one attempt with count 3", st.Attempts)
	}

	reconciled(&st, 2, 0, poll, shadway.ObservationConfirmed, nil)
	if len(st.Attempts) != 2 {
		t.Fatalf("attempts = %d, want the judged execution split from the unjudged ones", len(st.Attempts))
	}
	if st.Attempts[0].Count != 2 || st.Attempts[0].Effect != "" {
		t.Errorf("unjudged = %+v, want count 2 with no effect", st.Attempts[0])
	}
	if st.Attempts[1].Count != 1 || st.Attempts[1].Effect != EffectConfirmed {
		t.Errorf("judged = %+v, want count 1, confirmed", st.Attempts[1])
	}
}

// TestStepHandlesCloseItems is the prod Hacker News job: the browser run's
// answer arrived as step e2, the model cited e2 in its finish, and the runtime
// refused it twice, so the job re-ran the browser to re-prove what it had.
func TestStepHandlesCloseItems(t *testing.T) {
	t.Parallel()
	var st State
	withPlan(&st, "Report the top post")
	run := shadway.Action{Name: "browser.run", Effect: shadway.EffectWrite, Params: map[string]any{"objective": "top HN post"}}
	execID := executed(&st, 1, 0, run, allowed, &shadway.Result{OK: true, Operation: &shadway.OperationPlacement{ID: "op_ABC123", Kind: "browser.run"}})
	st.Operations = append(st.Operations, OperationRef{ID: "op_ABC123", Kind: "browser.run", CausedBy: execID})
	st.History = append(st.History, Event{
		ID: "pending_wake", Wake: 2, Kind: EventLoopNote,
		Loop: &ledger.LoopEvent{Code: "await_signal"},
		Note: `external event: operation.completed {"kind":"operation.completed","operation":"op_ABC123","status":"completed"}`,
	})
	confirmOperationAttempt(&st, OperationSnapshot{ID: "op_ABC123", Status: "completed", EvidenceRefs: []string{"cap_1"}}, 2)

	closeItem(&st, PlanClose{ID: "wi_1", Status: WorkDone, Evidence: []string{"e2"}}, 2)
	if it := st.Plan.Items[0]; it.Status != WorkDone || it.Closure != ClosureConfirmed {
		t.Fatalf("item = %+v, want done and confirmed by the step that delivered the run's result", it)
	}

	var other State
	withPlan(&other, "Report the top post")
	closeItem(&other, PlanClose{ID: "wi_1", Status: WorkDone, Evidence: []string{"e7"}}, 2)
	if other.Plan.Items[0].Status == WorkDone {
		t.Fatal("a step handle that names no step must not close an item")
	}
}

func TestDuplicateWrite(t *testing.T) {
	t.Parallel()
	order := shadway.Action{Name: "it.order_laptop", Effect: shadway.EffectWrite, Params: map[string]any{"employee_id": "emp_7781"}}
	lookup := shadway.Action{Name: "it.get_order_status", Effect: shadway.EffectRead, Params: map[string]any{"order_id": "ORD-1"}}
	cases := []struct {
		name    string
		prior   func(*State)
		next    shadway.Action
		wantDup bool
	}{
		{
			name:    "an identical write that went through",
			prior:   func(st *State) { executed(st, 1, 0, order, allowed, okRes) },
			next:    order,
			wantDup: true,
		},
		{
			name:  "the same recipient with new words",
			prior: func(st *State) { executed(st, 1, 0, send("ap@acme.example"), allowed, okRes) },
			next:  func() shadway.Action { a := send("ap@acme.example"); a.Params["body"] = "A second reminder."; return a }(),
		},
		{
			name: "a write that failed",
			prior: func(st *State) {
				executed(st, 1, 0, order, allowed, &shadway.Result{OK: false, Err: "timeout", Indeterminate: true})
			},
			next: order,
		},
		{
			name: "a write reconciliation refuted",
			prior: func(st *State) {
				executed(st, 1, 0, order, allowed, okRes)
				reconciled(st, 1, 0, order, shadway.ObservationRefuted, nil)
			},
			next: order,
		},
		{
			name:  "a read",
			prior: func(st *State) { executed(st, 1, 0, lookup, allowed, okRes) },
			next:  lookup,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var st State
			tc.prior(&st)
			if _, dup := duplicateWrite(st, tc.next); dup != tc.wantDup {
				t.Fatalf("duplicate = %v, want %v", dup, tc.wantDup)
			}
		})
	}
}

func TestRepeatBlocked(t *testing.T) {
	t.Parallel()
	bounced := &shadway.Result{OK: false, Err: "550 5.1.1 mailbox unavailable"}
	cases := []struct {
		name        string
		prior       func(*State)
		retry       shadway.Action
		version     int
		wantBlocked bool
	}{
		{
			name:        "definitive failure blocks a resend with new wording",
			prior:       func(st *State) { executed(st, 1, 0, send("accounts@acme.example"), allowed, bounced) },
			retry:       func() shadway.Action { a := send("accounts@acme.example"); a.Params["body"] = "Second try."; return a }(),
			version:     1,
			wantBlocked: true,
		},
		{
			name:    "a different recipient is a different attempt",
			prior:   func(st *State) { executed(st, 1, 0, send("accounts@acme.example"), allowed, bounced) },
			retry:   send("ap@acme.example"),
			version: 1,
		},
		{
			name: "a transient failure does not block",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), allowed, &shadway.Result{OK: false, Err: "timeout", Indeterminate: true})
			},
			retry:   send("ap@acme.example"),
			version: 1,
		},
		{
			name: "a temporary denial does not block",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), shadway.Decision{Verdict: shadway.Deny, Reason: "quiet_hours", RetryAt: wpNow.Add(time.Hour), MandateVersion: 1}, nil)
			},
			retry:   send("ap@acme.example"),
			version: 1,
		},
		{
			name: "a policy denial blocks under the same mandate version",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), shadway.Decision{Verdict: shadway.Deny, Reason: "no_matching_allow", MandateVersion: 1}, nil)
			},
			retry:       send("ap@acme.example"),
			version:     1,
			wantBlocked: true,
		},
		{
			name: "a policy denial clears when the mandate is amended",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), shadway.Decision{Verdict: shadway.Deny, Reason: "no_matching_allow", MandateVersion: 1}, nil)
			},
			retry:   send("ap@acme.example"),
			version: 2,
		},
		{
			name: "a later success supersedes an earlier failure",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), allowed, bounced)
				executed(st, 2, 0, send("ap@acme.example"), allowed, okRes)
			},
			retry:   send("ap@acme.example"),
			version: 1,
		},
		{
			name: "a permanent failure lifts once the task has progressed since",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), allowed, bounced)
				st.Progress.LastProgressWake = 3 // the maintainer's approval arrived
			},
			retry:   send("ap@acme.example"),
			version: 1,
		},
		{
			name: "a declined approval does not block",
			prior: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), shadway.Decision{Verdict: shadway.Pause, MandateVersion: 1}, nil)
			},
			retry:   send("ap@acme.example"),
			version: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var st State
			tc.prior(&st)
			_, blocked := repeatBlocked(st, tc.retry, tc.version)
			if blocked != tc.wantBlocked {
				t.Fatalf("blocked = %v, want %v (attempts %+v)", blocked, tc.wantBlocked, st.Attempts)
			}
		})
	}
}

// closureState builds a two-item plan: wi_1 "Email Ahmed for approval" and
// wi_2 "Provision GitHub access", with an email sent while wi_1 was active.
func closureState() (State, string) {
	var st State
	withPlan(&st, "Email Ahmed for approval", "Provision GitHub access")
	executed(&st, 1, 0, send("ahmed@corp.example"), allowed, okRes)
	return st, st.Attempts[0].ID
}

func TestComputeClosure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		setup       func(*State) (item WorkItem, evidence []string)
		wantClosure Closure
		wantRefuse  string
	}{
		{
			name: "a sent email does not close an unrelated item",
			setup: func(st *State) (WorkItem, []string) {
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{st.Attempts[0].ID}
			},
			wantRefuse: "no cited evidence belongs to wi_2",
		},
		{
			name: "a sent email on its own item is recorded but unconfirmed",
			setup: func(st *State) (WorkItem, []string) {
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{st.Attempts[0].ID}
			},
			wantClosure: ClosureUnconfirmed,
		},
		{
			name: "a confirmed effect on its own item confirms it",
			setup: func(st *State) (WorkItem, []string) {
				reconciled(st, 1, 0, send("ahmed@corp.example"), shadway.ObservationConfirmed, map[string]any{"delivered": true})
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{st.Attempts[0].ID}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a confirmed effect from another item does not transfer",
			setup: func(st *State) (WorkItem, []string) {
				reconciled(st, 1, 0, send("ahmed@corp.example"), shadway.ObservationConfirmed, map[string]any{"delivered": true})
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{st.Attempts[0].ID}
			},
			wantRefuse: "no cited evidence belongs to wi_2",
		},
		{
			name: "a refuted effect blocks closure",
			setup: func(st *State) (WorkItem, []string) {
				reconciled(st, 1, 0, send("ahmed@corp.example"), shadway.ObservationRefuted, map[string]any{"delivered": false})
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{st.Attempts[0].ID}
			},
			wantRefuse: "did NOT happen",
		},
		{
			name: "structured criteria close only on the verified world",
			setup: func(st *State) (WorkItem, []string) {
				st.World.Upsert(Fact{Key: "github.team.engineering.member", Value: true, Status: FactVerified})
				it, _ := st.Plan.itemOf("wi_2")
				it.Criteria = []shadway.Constraint{{Key: "github.team.engineering.member", OneOf: []any{true}}}
				return it, nil
			},
			wantClosure: ClosureVerified,
		},
		{
			name: "unmet criteria refuse whatever is cited",
			setup: func(st *State) (WorkItem, []string) {
				it, _ := st.Plan.itemOf("wi_2")
				it.Criteria = []shadway.Constraint{{Key: "github.team.engineering.member", OneOf: []any{true}}}
				return it, []string{st.Attempts[0].ID}
			},
			wantRefuse: "criteria are unmet",
		},
		{
			name: "a successful read is its own effect",
			setup: func(st *State) (WorkItem, []string) {
				st.Plan.activate("wi_2", 2)
				executed(st, 2, 0, shadway.Action{Name: "github.get_membership", Effect: shadway.EffectRead, Params: map[string]any{"user": "sarah"}}, allowed, okRes)
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{st.Attempts[1].ID}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "an answered wait opened by the item confirms it",
			setup: func(st *State) (WorkItem, []string) {
				st.Continuations = append(st.Continuations, Continuation{
					ID: "cont:x", CausedBy: st.Attempts[0].ExecutionEventID, Status: ContinuationSatisfied,
				})
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{"w1"}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "the person's answer given while the item was open confirms it",
			setup: func(st *State) (WorkItem, []string) {
				// Recorded the way the loop records it: the person's unverified claim.
				st.World.Upsert(Fact{ID: "user_input:t:3:response", Key: "user_input.response", Value: "yes, approved", Status: FactAsserted, ObservedAt: wpNow.Add(time.Hour)})
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{"fact:user_input.response"}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a read-back made after an unconfirmed closure confirms it",
			setup: func(st *State) (WorkItem, []string) {
				applyPlanUpdate(st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDone, Evidence: []string{st.Attempts[0].ID}}}}, 1, wpNow)
				executed(st, 2, 0, shadway.Action{Name: "mailbox.read_thread", Effect: shadway.EffectRead, Params: map[string]any{"thread_id": "thr_1"}}, allowed, okRes)
				it, _ := st.Plan.itemOf("wi_1")
				return it, []string{st.Attempts[1].ID}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a read under one item settles another open item",
			setup: func(st *State) (WorkItem, []string) {
				// One call answers two questions: its read-back, made under
				// wi_1, is what shows wi_2 happened too.
				executed(st, 2, 0, shadway.Action{Name: "phone.get_call", Effect: shadway.EffectRead, Params: map[string]any{"call_id": "call_1"}}, allowed, okRes)
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{st.Attempts[1].ID}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a read from before the item opened does not settle it",
			setup: func(st *State) (WorkItem, []string) {
				executed(st, 2, 0, shadway.Action{Name: "phone.get_call", Effect: shadway.EffectRead, Params: map[string]any{"call_id": "call_1"}}, allowed, okRes)
				it, _ := st.Plan.itemOf("wi_2")
				it.OpenedWake = 3
				return it, []string{st.Attempts[1].ID}
			},
			wantRefuse: "no cited evidence belongs to wi_2",
		},
		{
			name: "an answered reply settles another open item",
			setup: func(st *State) (WorkItem, []string) {
				st.Continuations = append(st.Continuations, Continuation{
					ID: "cont:x", CausedBy: st.Attempts[0].ExecutionEventID, Status: ContinuationSatisfied,
				})
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{"w1"}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a completed call with its record settles another open item",
			setup: func(st *State) (WorkItem, []string) {
				// The call was placed under wi_1; its record shows what the
				// person said, which answers wi_2.
				st.Operations = append(st.Operations, OperationRef{ID: "op_call", Kind: "phone.call", CausedBy: st.Attempts[0].ExecutionEventID})
				st.OperationSnapshots = append(st.OperationSnapshots, OperationSnapshot{ID: "op_call", Kind: "phone.call", Status: "completed", EvidenceRefs: []string{"phone-call:exec:t:0:0"}})
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{"op_call"}
			},
			wantClosure: ClosureConfirmed,
		},
		{
			name: "a completed operation with no record does not settle it",
			setup: func(st *State) (WorkItem, []string) {
				st.Operations = append(st.Operations, OperationRef{ID: "op_call", Kind: "phone.call", CausedBy: st.Attempts[0].ExecutionEventID})
				st.OperationSnapshots = append(st.OperationSnapshots, OperationSnapshot{ID: "op_call", Kind: "phone.call", Status: "completed"})
				it, _ := st.Plan.itemOf("wi_2")
				return it, []string{"op_call"}
			},
			wantRefuse: "no cited evidence belongs to wi_2",
		},
		{
			name: "no evidence is refused",
			setup: func(st *State) (WorkItem, []string) {
				it, _ := st.Plan.itemOf("wi_1")
				return it, nil
			},
			wantRefuse: "cite evidence",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, _ := closureState()
			it, evidence := tc.setup(&st)
			closure, why := computeClosure(st, it, evidence)
			if closure != tc.wantClosure {
				t.Fatalf("closure = %q (%s), want %q", closure, why, tc.wantClosure)
			}
			if tc.wantRefuse != "" && !strings.Contains(why, tc.wantRefuse) {
				t.Fatalf("reason = %q, want it to mention %q", why, tc.wantRefuse)
			}
		})
	}
}

func TestApplyPlanUpdateActivatesAndAdvances(t *testing.T) {
	t.Parallel()
	var st State
	applyPlanUpdate(&st, PlanUpdate{Add: []PlanItemSpec{
		{Title: "Create the HRIS record"},
		{Title: "Enroll payroll", DependsOn: []string{"wi_1"}},
		{Title: "Order laptop", DependsOn: []string{"wi_9"}},
	}}, 0, wpNow)

	if st.Plan.ActiveID != "wi_1" {
		t.Fatalf("active = %q, want the first ready item", st.Plan.ActiveID)
	}
	if deps := st.Plan.Items[2].DependsOn; len(deps) != 0 {
		t.Errorf("unknown dependency kept: %v", deps)
	}
	if len(st.Progress.Notices) != 1 || !strings.Contains(st.Progress.Notices[0], "unknown item") {
		t.Errorf("notices = %v, want one about the unknown dependency", st.Progress.Notices)
	}

	st.Progress.Notices = nil
	applyPlanUpdate(&st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDropped}}}, 1, wpNow)
	if st.Plan.Items[0].Status != WorkActive {
		t.Fatal("a drop without a reason must be refused")
	}
	applyPlanUpdate(&st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDropped, Reason: "HR already created it"}}}, 1, wpNow)
	if st.Plan.Items[0].Status != WorkDropped || st.Plan.ActiveID != "wi_2" {
		t.Fatalf("after drop: status %q, active %q; want dropped and wi_2 (its dependency closed)", st.Plan.Items[0].Status, st.Plan.ActiveID)
	}
}

func TestApplyPlanUpdateReportsUnparseableCall(t *testing.T) {
	t.Parallel()
	var st State
	applyPlanUpdate(&st, PlanUpdate{ParseError: "unexpected end of JSON input", Add: []PlanItemSpec{{Title: "x"}}}, 0, wpNow)
	if len(st.Plan.Items) != 0 {
		t.Fatal("a call whose arguments did not parse must not apply anything")
	}
	if len(st.Progress.Notices) != 1 || !strings.Contains(st.Progress.Notices[0], "did not parse") {
		t.Fatalf("notices = %v", st.Progress.Notices)
	}
}

func TestCommitmentsCiteTheirSourceAndCarryItsTrust(t *testing.T) {
	t.Parallel()
	var st State
	st.History = append(st.History, Event{
		ID: "event:inbound", Kind: EventLoopNote, Wake: 2,
		Loop: &ledger.LoopEvent{Code: "await_signal"}, Note: "mailbox.message_received {\"body\":\"ACH on Oct 2\"}",
	})
	applyPlanUpdate(&st, PlanUpdate{Commitments: []CommitmentProposal{
		{Party: "Acme AP", Direction: CommitmentReceived, Description: "Pay INV-1842 by ACH", Due: "2026-10-02", SourceEvent: "e1"},
		{Party: "Acme AP", Direction: CommitmentReceived, Description: "Something unsourced", SourceEvent: "e99"},
	}}, 2, wpNow)

	if len(st.Commitments) != 1 {
		t.Fatalf("commitments = %+v, want only the sourced one", st.Commitments)
	}
	c := st.Commitments[0]
	if c.Trust != "unverified" || c.Direction != CommitmentReceived || c.By.Format("2006-01-02") != "2026-10-02" {
		t.Errorf("commitment = %+v, want an unverified received promise due 2026-10-02", c)
	}

	applyPlanUpdate(&st, PlanUpdate{Settle: []CommitmentSettle{{ID: c.ID, Status: CommitmentDischarged}}}, 3, wpNow)
	if st.Commitments[0].Status != CommitmentActive {
		t.Fatal("discharging without evidence must be refused")
	}
	st.World.Upsert(Fact{Key: "invoice.status", Value: "paid", Status: FactVerified})
	applyPlanUpdate(&st, PlanUpdate{Settle: []CommitmentSettle{{ID: c.ID, Status: CommitmentDischarged, Evidence: "fact:invoice.status"}}}, 3, wpNow)
	if st.Commitments[0].Status != CommitmentDischarged {
		t.Fatalf("status = %q, want discharged with evidence", st.Commitments[0].Status)
	}
}

func TestCheckFinish(t *testing.T) {
	t.Parallel()
	confirmedItem := func(st *State, id string) {
		i, _ := st.Plan.item(id)
		st.Plan.Items[i].Status, st.Plan.Items[i].Closure = WorkDone, ClosureConfirmed
	}
	cases := []struct {
		name     string
		setup    func(*State)
		wantOK   bool
		wantHint string
		onlyConf bool
	}{
		{
			name: "every item confirmed",
			setup: func(st *State) {
				withPlan(st, "a", "b")
				confirmedItem(st, "wi_1")
				confirmedItem(st, "wi_2")
			},
			wantOK: true,
		},
		{
			name: "six confirmed items do not vouch for an unconfirmed seventh",
			setup: func(st *State) {
				withPlan(st, "1", "2", "3", "4", "5", "6", "7")
				for _, id := range []string{"wi_1", "wi_2", "wi_3", "wi_4", "wi_5", "wi_6"} {
					confirmedItem(st, id)
				}
				st.Plan.Items[6].Status, st.Plan.Items[6].Closure = WorkDone, ClosureUnconfirmed
			},
			wantHint: "wi_7 (7) is unconfirmed",
			onlyConf: true,
		},
		{
			name: "an open item blocks",
			setup: func(st *State) {
				withPlan(st, "a", "b")
				confirmedItem(st, "wi_1")
			},
			wantHint: "wi_2 (b) is still",
		},
		{
			name: "dropping everything is not success",
			setup: func(st *State) {
				withPlan(st, "a")
				st.Plan.Items[0].Status, st.Plan.Items[0].DropReason = WorkDropped, "not needed"
			},
			wantHint: "every item was dropped",
		},
		{
			name: "a promise we made and never kept blocks",
			setup: func(st *State) {
				withPlan(st, "a")
				confirmedItem(st, "wi_1")
				st.Commitments = []Commitment{{ID: "cmt_1", Party: "Jane", Direction: CommitmentMade, Description: "send the W-9", Status: CommitmentActive}}
			},
			wantHint: "we still owe Jane",
		},
		{
			name: "a breached promise that was later made good does not block",
			setup: func(st *State) {
				withPlan(st, "a")
				confirmedItem(st, "wi_1")
				st.Commitments = []Commitment{{ID: "cmt_1", Party: "Acme AP", Direction: CommitmentReceived, Description: "ACH on Oct 2", Status: CommitmentBreached}}
			},
			wantOK: true,
		},
		{
			name: "a plan-less run with only a sent email has shown nothing",
			setup: func(st *State) {
				executed(st, 1, 0, send("ap@acme.example"), allowed, okRes)
			},
			wantHint: "nothing the runtime observed",
		},
		{
			name: "a plan-less read-only run finishes on its reads",
			setup: func(st *State) {
				executed(st, 1, 0, shadway.Action{Name: "research.search", Effect: shadway.EffectRead, Params: map[string]any{"q": "x"}}, allowed, okRes)
			},
			wantOK: true,
		},
		{
			name: "a running operation blocks",
			setup: func(st *State) {
				withPlan(st, "a")
				confirmedItem(st, "wi_1")
				st.Operations = []OperationRef{{ID: "op_1", Kind: "browser"}}
			},
			wantHint: "operation op_1 (browser) is still running",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var st State
			tc.setup(&st)
			unmet := checkFinish(Task{}, st)
			if tc.wantOK {
				if len(unmet) != 0 {
					t.Fatalf("unmet = %v, want none", unmet)
				}
				return
			}
			if !strings.Contains(strings.Join(unmet, "; "), tc.wantHint) {
				t.Fatalf("unmet = %v, want it to mention %q", unmet, tc.wantHint)
			}
			if got := onlyUnconfirmed(st, unmet); got != tc.onlyConf {
				t.Fatalf("onlyUnconfirmed = %v, want %v", got, tc.onlyConf)
			}
		})
	}
}

func TestAssessProgressCountsStateChangeNotActivity(t *testing.T) {
	t.Parallel()
	var st State
	withPlan(&st, "Find the AP contact")
	if v := assessProgress(&st, DirectiveContinue, 0, false, 3, 6); v != stallNone {
		t.Fatalf("first wake establishes the baseline, got %v", v)
	}

	// Distinct successful searches that teach the task nothing are a stall.
	var verdicts []stallVerdict
	for wake := 1; wake <= 6; wake++ {
		executed(&st, wake, 0, shadway.Action{Name: "research.search", Effect: shadway.EffectRead, Params: map[string]any{"q": wake}}, allowed, okRes)
		verdicts = append(verdicts, assessProgress(&st, DirectiveContinue, wake, false, 3, 6))
	}
	want := []stallVerdict{stallNone, stallNone, stallWarn, stallWarn, stallWarn, stallPause}
	for i := range want {
		if verdicts[i] != want[i] {
			t.Fatalf("verdicts = %v, want %v", verdicts, want)
		}
	}

	// Parking to wait is waiting, not spinning: it neither counts nor resets.
	before := st.Progress.StallWakes
	if v := assessProgress(&st, DirectiveAwait, 7, false, 3, 6); v != stallNone || st.Progress.StallWakes != before {
		t.Fatalf("await: verdict %v, stall %d; want no change from %d", v, st.Progress.StallWakes, before)
	}

	// A verified fact is progress, and resets the count.
	st.World.Upsert(Fact{Key: "ap.email", Value: "ap@acme.example", Status: FactVerified, ObservedAt: wpNow})
	if v := assessProgress(&st, DirectiveContinue, 8, false, 3, 6); v != stallNone || st.Progress.StallWakes != 0 {
		t.Fatalf("after a verified fact: verdict %v, stall %d; want reset", v, st.Progress.StallWakes)
	}

	// The person answering is progress by definition.
	st.Progress.StallWakes = 5
	if v := assessProgress(&st, DirectiveContinue, 9, true, 3, 6); v != stallNone || st.Progress.StallWakes != 0 {
		t.Fatalf("after input: verdict %v, stall %d; want reset", v, st.Progress.StallWakes)
	}
}

func TestCompletedOperationWithEvidenceConfirmsItsAttempt(t *testing.T) {
	cases := []struct {
		name        string
		snap        OperationSnapshot
		wantClosure Closure
	}{
		{
			name:        "verified action",
			snap:        OperationSnapshot{ID: "op_1", Status: "completed", EvidenceRefs: []string{"op_1#check"}},
			wantClosure: ClosureConfirmed,
		},
		{
			name:        "completed without proof",
			snap:        OperationSnapshot{ID: "op_1", Status: "completed"},
			wantClosure: ClosureUnconfirmed,
		},
		{
			name:        "failed",
			snap:        OperationSnapshot{ID: "op_1", Status: "failed", EvidenceRefs: []string{"op_1#check"}},
			wantClosure: ClosureUnconfirmed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var st State
			withPlan(&st, "File the contract")
			run := shadway.Action{Name: "actions.run", Effect: shadway.EffectWrite, Params: map[string]any{"action": "file_contract"}}
			execID := executed(&st, 1, 0, run, allowed, okRes)
			st.Operations = []OperationRef{{ID: "op_1", Kind: "actions.run", CausedBy: execID}}

			confirmOperationAttempt(&st, tc.snap, 2)
			st.Operations = nil // the loop drops a terminal operation's ref

			applyPlanUpdate(&st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDone, Evidence: []string{st.Attempts[0].ID}}}}, 2, wpNow)
			it, _ := st.Plan.itemOf("wi_1")
			if it.Status != WorkDone || it.Closure != tc.wantClosure {
				t.Fatalf("item = %s/%s, want done/%s", it.Status, it.Closure, tc.wantClosure)
			}
		})
	}
}

// TestObservedRunSettlesTheStepItReportedDuring replays the prod Hacker News
// job: the planner started a browser run before it wrote its plan, so the run's
// attempt belonged to no step, and every citation of its result was refused.
// The planner then ran the same browser step twice more to manufacture
// evidence. An observed run is a read: it settles the step it reported during,
// cited by attempt, operation, or capture, on any later wake.
func TestObservedRunSettlesTheStepItReportedDuring(t *testing.T) {
	for _, cite := range []string{"a1", "op_1", "bcp_2"} {
		t.Run(cite, func(t *testing.T) {
			var st State
			run := shadway.Action{Name: "browser.run", Effect: shadway.EffectWrite, Params: map[string]any{"objective": "report the top post"}}
			execID := executed(&st, 0, 0, run, allowed, okRes)
			st.Operations = []OperationRef{{ID: "op_1", Kind: "browser.run", CausedBy: execID}}
			applyPlanUpdate(&st, PlanUpdate{Add: []PlanItemSpec{{Title: "Report the top post"}}}, 1, wpNow)

			confirmOperationAttempt(&st, OperationSnapshot{
				ID: "op_1", Status: "completed", Observed: true, EvidenceRefs: []string{"bcp_1", "bcp_2"},
			}, 2)
			st.Operations = nil // the loop drops a terminal operation's ref

			applyPlanUpdate(&st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDone, Evidence: []string{cite}}}}, 3, wpNow)
			it, _ := st.Plan.itemOf("wi_1")
			if it.Status != WorkDone || it.Closure != ClosureConfirmed {
				t.Fatalf("item = %s/%s, want done/confirmed; notices %v", it.Status, it.Closure, st.Progress.Notices)
			}
		})
	}
}

// TestUnprovenRunSettlesNothingElse proves a browser run with no evidence of
// its own, a write the browsing model only reported or a payment its own page
// called done, cannot settle a step it was not started for.
func TestUnprovenRunSettlesNothingElse(t *testing.T) {
	var st State
	run := shadway.Action{Name: "browser.run", Effect: shadway.EffectWrite, Params: map[string]any{"objective": "pay the invoice"}}
	execID := executed(&st, 0, 0, run, allowed, okRes)
	st.Operations = []OperationRef{{ID: "op_1", Kind: "browser.run", CausedBy: execID}}
	applyPlanUpdate(&st, PlanUpdate{Add: []PlanItemSpec{{Title: "Pay the invoice"}}}, 1, wpNow)

	confirmOperationAttempt(&st, OperationSnapshot{ID: "op_1", Status: "completed"}, 2)
	st.Operations = nil

	applyPlanUpdate(&st, PlanUpdate{Close: []PlanClose{{ID: "wi_1", Status: WorkDone, Evidence: []string{"op_1"}}}}, 3, wpNow)
	if it, _ := st.Plan.itemOf("wi_1"); it.Status == WorkDone {
		t.Fatalf("an unproven run closed the step as %s", it.Closure)
	}
}

// TestObservedRunIsShownUnderTheStep proves the planner is shown a read it can
// cite for the active step, even one made before the step existed, so it cites
// it instead of running the read again.
func TestObservedRunIsShownUnderTheStep(t *testing.T) {
	var st State
	run := shadway.Action{Name: "browser.run", Effect: shadway.EffectWrite, Params: map[string]any{"objective": "report the top post"}}
	execID := executed(&st, 0, 0, run, allowed, okRes)
	st.Operations = []OperationRef{{ID: "op_1", Kind: "browser.run", CausedBy: execID}}
	applyPlanUpdate(&st, PlanUpdate{Add: []PlanItemSpec{{Title: "Report the top post"}}}, 1, wpNow)
	confirmOperationAttempt(&st, OperationSnapshot{ID: "op_1", Status: "completed", Observed: true, EvidenceRefs: []string{"bcp_1"}}, 2)
	st.Operations = nil

	prompt, err := WorkingSetCompiler{}.Compile(Task{ID: "t"}, st, Trigger{Wake: 3})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, m := range prompt.Messages {
		text.WriteString(m.Content)
	}
	for _, want := range []string{"Reads made while this item was open", "a1 browser.run", "observed (changed nothing)", "proven by 1 runtime record"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("working set is missing %q:\n%s", want, text.String())
		}
	}
}
