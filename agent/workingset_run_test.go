package agent_test

import (
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

// guardConfig runs the loop fast: short approval and input waits, and a
// planning backoff that never slows a test down.
func guardConfig(mode agent.GuardMode) agent.Config {
	return agent.Config{
		MaxWakes:        40,
		GuardMode:       mode,
		ApprovalTimeout: 50 * time.Millisecond,
		PlanBackoff:     time.Millisecond,
	}
}

func loopNotes(events []agent.Event, code string) int {
	n := 0
	for _, ev := range events {
		if ev.Kind == agent.EventLoopNote && ev.Loop != nil && ev.Loop.Code == code {
			n++
		}
	}
	return n
}

func TestPlanUpdateAttributesAttemptsToTheActiveItem(t *testing.T) {
	t.Parallel()
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{{
		Update:  &agent.PlanUpdate{Add: []agent.PlanItemSpec{{Title: "Cancel Hulu"}, {Title: "Confirm the refund"}}},
		Actions: []shadway.ProposedAction{cancel},
		Next:    agent.Directive{Kind: agent.DirectiveContinue},
	}}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, agent.Config{MaxWakes: 2})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	st := h.store.snapshot()
	if len(st.Plan.Items) != 2 || st.Plan.ActiveID != "wi_1" {
		t.Fatalf("plan = %+v, want two items with wi_1 active", st.Plan)
	}
	if len(st.Attempts) != 1 || st.Attempts[0].ItemID != "wi_1" || st.Attempts[0].Transport != agent.TransportOK {
		t.Fatalf("attempts = %+v, want one ok attempt on wi_1", st.Attempts)
	}
}

func TestEnforcedRepeatBlockNeverRetriesADefinitiveFailure(t *testing.T) {
	t.Parallel()
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, guardConfig(agent.GuardEnforce))
	h.executor.result = shadway.Result{OK: false, Err: "account_not_found"}
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveFail}}

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 1 {
		t.Fatalf("executions = %d, want 1: the identical retry of a definitive failure must be refused", got)
	}
	var rejected bool
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventActionRejected && ev.Rejection != nil && ev.Rejection.Reason == string(agent.RejectRepeatBlocked) {
			rejected = true
		}
	}
	if !rejected {
		t.Fatal("want the repeat recorded as a repeat_blocked rejection")
	}
	prompts := h.planner.seenPrompts()
	if !strings.Contains(prompts[2].System, "Do not repeat") || !strings.Contains(prompts[2].System, "refused:") {
		t.Fatalf("the model must see the dead end and the refusal:\n%s", prompts[2].System)
	}
}

// TestEnforcedGuardRefusesAnIdenticalWriteThatWentThrough is the double
// laptop order Haiku 5.5 placed in the onboarding eval: a write that already
// succeeded, proposed again word for word, is refused instead of repeated.
func TestEnforcedGuardRefusesAnIdenticalWriteThatWentThrough(t *testing.T) {
	t.Parallel()
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, guardConfig(agent.GuardEnforce))
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveFail}}

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 1 {
		t.Fatalf("executions = %d, want 1: the identical second write must be refused", got)
	}
	var rejected bool
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventActionRejected && ev.Rejection != nil && ev.Rejection.Reason == string(agent.RejectDuplicateWrite) {
			rejected = true
		}
	}
	if !rejected {
		t.Fatal("want the repeat recorded as a duplicate_write rejection")
	}
}

func TestWarnedRepeatStillExecutesButIsRecorded(t *testing.T) {
	t.Parallel()
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveFail}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, guardConfig(agent.GuardWarn))
	h.executor.result = shadway.Result{OK: false, Err: "account_not_found"}

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 2 {
		t.Fatalf("executions = %d, want 2: warn mode changes nothing", got)
	}
	if loopNotes(h.recorder.all(), "repeat_would_block") != 1 {
		t.Fatal("want a repeat_would_block note so warn mode can be judged from real runs")
	}
}

func TestEnforcedFinishIsRefusedThenAsksThePerson(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, guardConfig(agent.GuardEnforce))
	// A model that claims success on every turn without ever doing anything.
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveDone}}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status == agent.StatusDone {
		t.Fatal("a finish with nothing observed must never be booked as done")
	}
	if got := loopNotes(h.recorder.all(), "finish_rejected"); got != 3 {
		t.Fatalf("finish_rejected notes = %d, want 3 (two refusals, then the question to the person)", got)
	}
	if _, ok := h.notifier.waitForOne(time.Second); !ok {
		t.Fatal("after repeated refusals the run must ask the person")
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused awaiting the person's answer", out.Status)
	}
	if !strings.Contains(h.planner.seenPrompts()[1].System, "finish refused") {
		t.Fatal("the refusal reason must reach the model on the next wake")
	}
}

func TestWarnedFinishProceedsButIsRecorded(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, guardConfig(agent.GuardWarn))
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveDone}}

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done: warn mode changes nothing", out.Status)
	}
	if loopNotes(h.recorder.all(), "finish_would_reject") != 1 {
		t.Fatal("want a finish_would_reject note")
	}
}

func TestEnforcedStallAsksThePersonAfterSixIdleTurns(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, guardConfig(agent.GuardEnforce))
	// Busy but going nowhere: a different successful action every turn that
	// never changes task state.
	var plans []agent.Plan
	for i := range 12 {
		plans = append(plans, agent.Plan{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel", Params: map[string]any{"try": float64(i)}}},
			Next:    agent.Directive{Kind: agent.DirectiveContinue},
		})
	}
	h.planner.plans = plans

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused on the stall question", out.Status)
	}
	events := h.recorder.all()
	if loopNotes(events, "stall_warn") == 0 || loopNotes(events, "stall_pause") != 1 {
		t.Fatalf("want stall warnings then one stall_pause; got warn=%d pause=%d",
			loopNotes(events, "stall_warn"), loopNotes(events, "stall_pause"))
	}
	note, ok := h.notifier.waitForOne(time.Second)
	if !ok || !strings.Contains(note.Body, "stuck") {
		t.Fatalf("want the person asked how to proceed, got %+v", note)
	}
	if got := h.planner.callCount(); got > 8 {
		t.Fatalf("planner calls = %d: the governor should stop a going-nowhere run within a few turns", got)
	}
}

func TestWarnModeStallAsksThePersonAtTheBackstop(t *testing.T) {
	t.Parallel()
	cfg := guardConfig(agent.GuardWarn)
	cfg.StallAskAfter = 10
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, cfg)
	var plans []agent.Plan
	for i := range 30 {
		plans = append(plans, agent.Plan{
			Actions: []shadway.ProposedAction{{Name: "browser.cancel", Params: map[string]any{"try": float64(i)}}},
			Next:    agent.Directive{Kind: agent.DirectiveContinue},
		})
	}
	h.planner.plans = plans

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("status = %s, want paused on the stall question", out.Status)
	}
	events := h.recorder.all()
	if loopNotes(events, "stall_would_pause") == 0 || loopNotes(events, "stall_pause") != 1 {
		t.Fatalf("want warn-mode notes then one stall_pause; got would_pause=%d pause=%d",
			loopNotes(events, "stall_would_pause"), loopNotes(events, "stall_pause"))
	}
	// The first turn sets the baseline; the next ten are the stall.
	if got := h.planner.callCount(); got != 11 {
		t.Fatalf("planner calls = %d, want the run stopped at the 10th stalled turn", got)
	}
}

func TestGuardsOffLeaveTheLoopUnchanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), nil, fixedClock{ref}, agent.Config{MaxWakes: 5})
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveDone}}
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	for _, ev := range h.recorder.all() {
		if ev.Kind == agent.EventLoopNote {
			t.Fatalf("guards off must record nothing new, got %+v", ev.Loop)
		}
	}
}

// TestReopenedRunNumbersWakesOnFromItsPredecessor proves a reopened task keeps
// counting wakes. Its old state records progress at wake 30; if the new run
// restarted at zero, a failure at its wake 1 would look older than that
// progress, and the repeat block would wrongly lift.
func TestReopenedRunNumbersWakesOnFromItsPredecessor(t *testing.T) {
	t.Parallel()
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{cancel}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
	}
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, guardConfig(agent.GuardEnforce))
	h.executor.result = shadway.Result{OK: false, Err: "account_not_found"}
	h.planner.whenExhausted = agent.Plan{Next: agent.Directive{Kind: agent.DirectiveFail}}
	sig := agent.EventSignal(shadway.ExternalEvent{
		Capability: "sms", Kind: "sms.received", TaskID: "task-1",
		Payload: map[string]any{"message_id": "msg_1", "body": "Try again?"},
	})
	h.store.state = agent.State{
		Status:      agent.StatusDone,
		History:     []agent.Event{{ID: "old", Kind: agent.EventLoopNote, Wake: 30}},
		Progress:    agent.Progress{LastProgressWake: 30},
		PendingWake: &sig,
	}

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got := len(h.executor.calls()); got != 1 {
		t.Fatalf("executions = %d, want 1: the reopened run retried a definitive failure", got)
	}
	for _, ev := range h.recorder.all() {
		if ev.Wake <= 30 {
			t.Fatalf("event %s recorded at wake %d, want wakes after the predecessor's 30", ev.ID, ev.Wake)
		}
	}
}

// finishPlans is a two-step job: the first turn adds the steps and cancels,
// then each later turn is one finish.
func finishPlans(finishes ...agent.Directive) []agent.Plan {
	cancel := shadway.ProposedAction{Name: "browser.cancel", Params: map[string]any{"account": "hulu"}}
	plans := []agent.Plan{{
		Update:  &agent.PlanUpdate{Add: []agent.PlanItemSpec{{Title: "Cancel Hulu"}, {Title: "Confirm the refund"}}},
		Actions: []shadway.ProposedAction{cancel},
		Next:    agent.Directive{Kind: agent.DirectiveContinue},
	}}
	for _, f := range finishes {
		plans = append(plans, agent.Plan{Next: f})
	}
	return plans
}

// closingSteps gives both steps a result: the cancel as done on its own
// attempt, the refund as dropped with the reason.
var closingSteps = []agent.PlanClose{
	{ID: "wi_1", Status: agent.WorkDone, Evidence: []string{"a1"}, Summary: "Cancelled; Hulu confirmed it."},
	{ID: "wi_2", Status: agent.WorkDropped, Reason: "The refund posts on the next statement, after this job ends."},
}

// TestFinishClosesItsSteps proves a finish carries each step's result and the
// job ends with every step closed: no "Done" beside "Not started".
func TestFinishClosesItsSteps(t *testing.T) {
	t.Parallel()
	h := newHarness(t, cancelTask(), finishPlans(agent.Directive{Kind: agent.DirectiveDone, Steps: closingSteps}), fixedClock{ref}, guardConfig(agent.GuardWarn))
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	st := h.store.snapshot()
	for _, it := range st.Plan.Items {
		if it.Status != agent.WorkDone && it.Status != agent.WorkDropped {
			t.Fatalf("%s is %s after finishing, want closed", it.ID, it.Status)
		}
	}
	if st.Plan.Items[0].Summary != "Cancelled; Hulu confirmed it." {
		t.Fatalf("wi_1 summary = %q, want the step's result", st.Plan.Items[0].Summary)
	}
}

// TestFinishWithOpenStepsIsRefusedOnce proves a finish that leaves a step out
// goes back to the model with the reason, even in warn mode, and the next
// finish that closes them ends the job.
func TestFinishWithOpenStepsIsRefusedOnce(t *testing.T) {
	t.Parallel()
	plans := finishPlans(
		agent.Directive{Kind: agent.DirectiveDone},
		agent.Directive{Kind: agent.DirectiveDone, Steps: closingSteps},
	)
	h := newHarness(t, cancelTask(), plans, fixedClock{ref}, guardConfig(agent.GuardWarn))
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %s, want done", out.Status)
	}
	if got := loopNotes(h.recorder.all(), "finish_steps_open"); got != 1 {
		t.Fatalf("finish_steps_open notes = %d, want 1", got)
	}
	if !strings.Contains(h.planner.seenPrompts()[2].System, "give every open step a result") {
		t.Fatal("the refusal must reach the model on the next wake")
	}
}
