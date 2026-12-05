package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

var base = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)

// buildChain seals a hash chain whose entries occur at the given times.
func buildChain(t *testing.T, taskID string, ats ...time.Time) []Entry {
	t.Helper()
	var prev Entry
	out := make([]Entry, 0, len(ats))
	for i, at := range ats {
		sealed, err := Link(prev, Entry{
			TaskID:   taskID,
			At:       at,
			Action:   shadway.Action{Name: fmt.Sprintf("act%d", i)},
			Decision: shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"},
		})
		if err != nil {
			t.Fatalf("Link entry %d: %v", i, err)
		}
		out = append(out, sealed)
		prev = sealed
	}
	return out
}

func TestMeterEmptyAndSingle(t *testing.T) {
	var m Meter // zero value: uses defaults

	if got := m.Active(nil); got != 0 {
		t.Fatalf("Active(nil) = %v, want 0", got)
	}
	if s := m.Sessions(nil); s != nil {
		t.Fatalf("Sessions(nil) = %v, want nil", s)
	}

	// A lone action has zero span but is real work: it bills the session floor.
	one := buildChain(t, "t", base)
	if got := m.Active(one); got != DefaultMinSession {
		t.Fatalf("Active(single) = %v, want the %v floor", got, DefaultMinSession)
	}
}

func TestMeterFloorsAnInstantBurst(t *testing.T) {
	var m Meter
	// Three actions within seconds: one session whose span is under the floor.
	burst := buildChain(t, "t", base, base.Add(2*time.Second), base.Add(5*time.Second))
	sessions := m.Sessions(burst)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	if sessions[0].Entries != 3 {
		t.Fatalf("session should hold 3 entries, got %d", sessions[0].Entries)
	}
	if got := m.Active(burst); got != DefaultMinSession {
		t.Fatalf("Active(burst) = %v, want the %v floor", got, DefaultMinSession)
	}
}

func TestMeterBillsRealSessionSpan(t *testing.T) {
	var m Meter
	// Gaps of 2m are under the 5m idle threshold: one continuous session of 4m.
	work := buildChain(t, "t", base, base.Add(2*time.Minute), base.Add(4*time.Minute))
	if got := m.Active(work); got != 4*time.Minute {
		t.Fatalf("Active = %v, want 4m", got)
	}
}

// TestMeterBillsWorkNotSleep is the whole point of the meter: a task that works
// briefly, sleeps for three weeks, then works briefly again must bill the minutes
// it worked — never the weeks it slept.
func TestMeterBillsWorkNotSleep(t *testing.T) {
	var m Meter
	threeWeeks := 21 * 24 * time.Hour
	entries := buildChain(t, "t",
		base,                               // ── session A: span 3m
		base.Add(1*time.Minute),            //
		base.Add(3*time.Minute),            //
		base.Add(threeWeeks),               // ── three-week durable sleep (excluded)
		base.Add(threeWeeks+2*time.Minute), // ── session B: span 2m
	)

	sessions := m.Sessions(entries)
	if len(sessions) != 2 {
		t.Fatalf("expected 2 sessions (a sleep splits them), got %d", len(sessions))
	}
	if sessions[0].Entries != 3 || sessions[1].Entries != 2 {
		t.Fatalf("session entry counts = %d,%d, want 3,2", sessions[0].Entries, sessions[1].Entries)
	}
	if got := m.Active(entries); got != 5*time.Minute {
		t.Fatalf("Active = %v, want 5m (3m + 2m), NOT the ~3 weeks of wall clock", got)
	}
}

func TestMeterCustomPolicy(t *testing.T) {
	m := Meter{IdleGap: time.Minute, MinSession: 10 * time.Second}
	// Gap 30s (≤ 1m, same session), then gap 2m (> 1m, splits).
	entries := buildChain(t, "t", base, base.Add(30*time.Second), base.Add(2*time.Minute+30*time.Second))
	sessions := m.Sessions(entries)
	if len(sessions) != 2 {
		t.Fatalf("expected 2 sessions under a 1m idle gap, got %d", len(sessions))
	}
	// Session A span 30s (> 10s floor); session B is a lone entry → 10s floor.
	if got := m.Active(entries); got != 40*time.Second {
		t.Fatalf("Active = %v, want 40s (30s + 10s floor)", got)
	}
}

func TestMeterIsOrderIndependent(t *testing.T) {
	var m Meter
	entries := buildChain(t, "t", base, base.Add(time.Minute), base.Add(2*time.Minute))
	want := m.Active(entries)

	// Reverse the slice; the meter sorts by time, so the result must not change.
	shuffled := []Entry{entries[2], entries[0], entries[1]}
	if got := m.Active(shuffled); got != want {
		t.Fatalf("Active depends on input order: got %v want %v", got, want)
	}
}

func TestBuildTraceVerifiesAndProjects(t *testing.T) {
	taskID := "task_trace"
	specs := []struct {
		at   time.Time
		name string
		ref  string
	}{
		{base, "sign_in", ""},
		{base.Add(5 * time.Second), "click_cancel", "s3://recordings/x.mp4"},
		{base.Add(10 * time.Second), "confirm", ""},
	}
	var prev Entry
	entries := make([]Entry, 0, len(specs))
	for _, s := range specs {
		sealed, err := Link(prev, Entry{
			TaskID:    taskID,
			At:        s.at,
			Action:    shadway.Action{Name: s.name},
			Decision:  shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"},
			ResultRef: s.ref,
		})
		if err != nil {
			t.Fatalf("Link: %v", err)
		}
		entries = append(entries, sealed)
		prev = sealed
	}

	tr := BuildTrace(taskID, entries, Meter{})
	if !tr.Verified {
		t.Fatal("a good chain should build a Verified trace")
	}
	if tr.TaskID != taskID || len(tr.Steps) != 3 {
		t.Fatalf("unexpected trace header/steps: %+v", tr)
	}
	for i, step := range tr.Steps {
		if step.Seq != int64(i+1) {
			t.Fatalf("step %d has seq %d, want %d", i, step.Seq, i+1)
		}
	}
	if tr.Steps[1].ResultRef != "s3://recordings/x.mp4" {
		t.Fatalf("result ref not projected: %q", tr.Steps[1].ResultRef)
	}
	if tr.Active != DefaultMinSession {
		t.Fatalf("Active = %v, want the %v floor (all within one burst)", tr.Active, DefaultMinSession)
	}
}

// TestBuildTraceFlagsTampering: a broken chain must be exported with
// Verified=false, not silently dropped — a learning/audit consumer has to be able
// to see the tampered task.
func TestBuildTraceFlagsTampering(t *testing.T) {
	entries := buildChain(t, "task_bad", base, base.Add(time.Second), base.Add(2*time.Second))
	entries[1].Action.Name = "tampered" // hash no longer matches the recorded Hash

	tr := BuildTrace("task_bad", entries, Meter{})
	if tr.Verified {
		t.Fatal("a tampered chain must produce Verified=false")
	}
	if len(tr.Steps) != 3 {
		t.Fatalf("tampered trace should still carry every step, got %d", len(tr.Steps))
	}
}

// memSink is a trivial TraceSink used to confirm the port shape works end to end.
type memSink struct {
	got    Trace
	called int
}

func (s *memSink) Export(_ context.Context, t Trace) error {
	s.got = t
	s.called++
	return nil
}

func TestTraceSinkReceivesTrace(t *testing.T) {
	entries := buildChain(t, "task_sink", base, base.Add(time.Second))
	tr := BuildTrace("task_sink", entries, Meter{})

	var sink memSink
	if err := sink.Export(context.Background(), tr); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if sink.called != 1 || sink.got.TaskID != "task_sink" {
		t.Fatalf("sink did not receive the trace: called=%d got=%+v", sink.called, sink.got)
	}
}

// TestOptionalFieldsAreDigestCompatible pins the additive schema changes' safety
// claim: entries written before Kind/Observation/Decision.RetryAt existed keep hashing to
// the same digest, or every pre-existing chain would fail verification after
// the upgrade. The mechanism is omitempty/nil omission — this test proves the
// zero values leave the canonical bytes untouched, and that chains mixing old-
// and new-shape entries verify end to end.
func TestOptionalFieldsAreDigestCompatible(t *testing.T) {
	legacy := Entry{
		TaskID:   "task-1",
		Action:   shadway.Action{Name: "browser.cancel"},
		Decision: shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"},
		At:       time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC),
	}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"kind", "observation", "recovery", "retry_at", "operation_id"} {
		if bytes.Contains(b, []byte(`"`+key+`"`)) {
			t.Errorf("zero-value %q serialized into the canonical bytes; legacy digests would change", key)
		}
	}

	// A chain that mixes a legacy-shaped entry with kinded execution and
	// reconciliation entries links and verifies.
	first, err := Link(Entry{}, legacy)
	if err != nil {
		t.Fatal(err)
	}
	executed := Entry{
		TaskID:      "task-1",
		OperationID: "event:6:task-1:0:0:execution",
		Kind:        KindActionExecuted,
		Action:      shadway.Action{Name: "email.send"},
		Decision:    shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"},
		Recovery: &shadway.RecoveryDecision{
			Condition: shadway.RecoveryIndeterminate, Response: shadway.RecoveryReconcile, Attempt: 1,
		},
		At: time.Date(2026, 8, 1, 12, 1, 0, 0, time.UTC),
	}
	second, err := Link(first, executed)
	if err != nil {
		t.Fatal(err)
	}
	reconciled := Entry{
		TaskID: "task-1",
		Kind:   KindActionReconciled,
		Action: shadway.Action{Name: "email.send"},
		Observation: &shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "sent/msg-42",
			Output:   map[string]any{"message_id": "msg-42"},
		},
		At: time.Date(2026, 8, 1, 12, 2, 0, 0, time.UTC),
	}
	third, err := Link(second, reconciled)
	if err != nil {
		t.Fatal(err)
	}
	if !Verify(Entry{}, first) || !Verify(first, second) || !Verify(second, third) {
		t.Fatal("a mixed legacy/kinded chain must verify end to end")
	}

	// The observation is inside the sealed bytes: altering it must break the seal.
	tampered := third
	tampered.Observation = &shadway.Observation{Status: shadway.ObservationRefuted}
	if Verify(second, tampered) {
		t.Fatal("tampering with an entry's Observation was not detected")
	}

	// The operation identity is also sealed: changing the idempotency key must
	// invalidate the entry, or an attacker could alias one effect to another.
	tamperedOperation := second
	tamperedOperation.OperationID = "event:other"
	if Verify(first, tamperedOperation) {
		t.Fatal("tampering with an entry's OperationID was not detected")
	}

	tamperedRecovery := second
	tamperedRecovery.Recovery = &shadway.RecoveryDecision{
		Condition: shadway.RecoveryIndeterminate, Response: shadway.RecoveryRetry, Attempt: 1,
	}
	if Verify(first, tamperedRecovery) {
		t.Fatal("tampering with an entry's recovery decision was not detected")
	}
}

// TestEntryValidate covers the payload invariant each kind must satisfy at Link
// time, and confirms an empty (pre-vocabulary) kind is left unconstrained so
// historical entries keep verifying.
func TestEntryValidate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		entry   Entry
		wantErr bool
	}{
		{
			name:  "legacy empty kind is unconstrained",
			entry: Entry{Kind: ""},
		},
		{
			name:  "executed needs an action name",
			entry: Entry{Kind: KindActionExecuted, Action: shadway.Action{Name: "mailbox.send"}},
		},
		{
			name:  "protected disclosure needs an action name",
			entry: Entry{Kind: KindActionDisclosed, Action: shadway.Action{Name: "browser.protected_fill"}},
		},
		{
			name:    "protected disclosure without a name fails",
			entry:   Entry{Kind: KindActionDisclosed},
			wantErr: true,
		},
		{
			name:    "executed without a name fails",
			entry:   Entry{Kind: KindActionExecuted},
			wantErr: true,
		},
		{
			name:  "denied names an action and carries no result ref",
			entry: Entry{Kind: KindActionDenied, Action: shadway.Action{Name: "mailbox.send"}},
		},
		{
			name:    "denied with a result ref fails",
			entry:   Entry{Kind: KindActionDenied, Action: shadway.Action{Name: "mailbox.send"}, ResultRef: "mailbox://message/1"},
			wantErr: true,
		},
		{
			name:  "rejected carries a reason",
			entry: Entry{Kind: KindActionRejected, Rejection: &Rejection{Reason: "schema_mismatch", Fields: []string{"body"}}},
		},
		{
			name:    "rejected without a reason fails",
			entry:   Entry{Kind: KindActionRejected, Rejection: &Rejection{}},
			wantErr: true,
		},
		{
			name:    "rejected without a payload fails",
			entry:   Entry{Kind: KindActionRejected},
			wantErr: true,
		},
		{
			name:  "reconciled carries an observation",
			entry: Entry{Kind: KindActionReconciled, Observation: &shadway.Observation{}},
		},
		{
			name:    "reconciled without an observation fails",
			entry:   Entry{Kind: KindActionReconciled},
			wantErr: true,
		},
		{
			name:  "inference completed carries usage",
			entry: Entry{Kind: KindInferenceCompleted, Inference: &shadway.InferenceUsage{RequestedModel: "m"}},
		},
		{
			name:    "inference completed without usage fails",
			entry:   Entry{Kind: KindInferenceCompleted},
			wantErr: true,
		},
		{
			name:  "inference failed carries a failure",
			entry: Entry{Kind: KindInferenceFailed, InferenceFailure: &InferenceFailure{Class: "rate_limited"}},
		},
		{
			name:    "inference failed without a failure fails",
			entry:   Entry{Kind: KindInferenceFailed},
			wantErr: true,
		},
		{
			name:  "loop note carries a code",
			entry: Entry{Kind: KindLoopNote, Loop: &LoopEvent{Code: "await_refused"}},
		},
		{
			name:    "loop note without a code fails",
			entry:   Entry{Kind: KindLoopNote, Loop: &LoopEvent{}},
			wantErr: true,
		},
		{
			name:  "operation opened names an action and carries an operation ref",
			entry: Entry{Kind: KindOperationOpened, Action: shadway.Action{Name: "browser.run"}, ResultRef: "operation://op_1"},
		},
		{
			name:    "operation opened without a name fails",
			entry:   Entry{Kind: KindOperationOpened, ResultRef: "operation://op_1"},
			wantErr: true,
		},
		{
			name:    "operation opened without an operation ref fails",
			entry:   Entry{Kind: KindOperationOpened, Action: shadway.Action{Name: "browser.run"}},
			wantErr: true,
		},
		{
			name:  "retrieval search carries a retrieval",
			entry: Entry{Kind: KindRetrievalSearched, Retrieval: &Retrieval{}},
		},
		{
			name:    "retrieval fetch without a retrieval fails",
			entry:   Entry{Kind: KindRetrievalFetched},
			wantErr: true,
		},
		{
			name:    "unknown kind fails",
			entry:   Entry{Kind: "action.teleported"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.entry.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("Validate() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
		})
	}
}

// TestLinkRejectsInvalidEntry proves a malformed entry never enters the chain:
// Link fails before it seals, so a bad kind/payload pairing cannot be persisted.
func TestLinkRejectsInvalidEntry(t *testing.T) {
	t.Parallel()
	if _, err := Link(Entry{}, Entry{Kind: KindActionExecuted}); err == nil {
		t.Fatal("Link sealed an execution with no action name; want error")
	}
}

// TestLinkChainsAcrossKinds seals one chain mixing every new kind beside the
// old ones and verifies it end to end, so the vocabulary extension does not
// break chain continuity.
func TestLinkChainsAcrossKinds(t *testing.T) {
	t.Parallel()
	entries := []Entry{
		{Kind: KindInferenceCompleted, At: base, Inference: &shadway.InferenceUsage{RequestedModel: "m"}},
		{Kind: KindActionRejected, At: base, Rejection: &Rejection{Reason: "schema_mismatch", Fields: []string{"body", "to"}}},
		{Kind: KindActionExecuted, At: base, Action: shadway.Action{Name: "mailbox.send"}, ResultRef: "mailbox://message/1"},
		{Kind: KindActionDenied, At: base, Action: shadway.Action{Name: "mailbox.send"}, Decision: shadway.Decision{Verdict: shadway.Deny, Reason: "requirements:unbacked_principal_claim"}},
		{Kind: KindInferenceFailed, At: base, InferenceFailure: &InferenceFailure{Class: "malformed_response", Attempt: 1}},
		{Kind: KindLoopNote, At: base, Loop: &LoopEvent{Code: "await_refused", Detail: "no executed outbound"}},
	}

	var prev Entry
	sealed := make([]Entry, 0, len(entries))
	for i, e := range entries {
		linked, err := Link(prev, e)
		if err != nil {
			t.Fatalf("Link entry %d (%s): %v", i, e.Kind, err)
		}
		sealed = append(sealed, linked)
		prev = linked
	}

	prev = Entry{}
	for i, e := range sealed {
		if !Verify(prev, e) {
			t.Fatalf("Verify failed at entry %d (%s)", i, e.Kind)
		}
		prev = e
	}
}
