package agent

import "testing"

func TestBindContinuations(t *testing.T) {
	t.Parallel()

	open := func(ids ...string) []Continuation {
		cs := make([]Continuation, 0, len(ids))
		for _, id := range ids {
			cs = append(cs, Continuation{ID: id, Status: ContinuationOpen})
		}
		return cs
	}

	cases := []struct {
		name      string
		conts     []Continuation
		named     []string
		blocked   bool
		wantBound []string
		wantOK    bool
	}{
		{
			name:      "one open, none named: auto-binds",
			conts:     open("cont:a"),
			wantBound: []string{"cont:a"},
			wantOK:    true,
		},
		{
			name:   "nothing open: refused",
			conts:  nil,
			wantOK: false,
		},
		{
			name:    "a blocked action refuses the wait",
			conts:   open("cont:a"),
			blocked: true,
			wantOK:  false,
		},
		{
			name:   "several open, none named: ambiguous, refused",
			conts:  open("cont:a", "cont:b"),
			wantOK: false,
		},
		{
			name:      "several open, one named: binds the named one",
			conts:     open("cont:a", "cont:b"),
			named:     []string{"cont:b"},
			wantBound: []string{"cont:b"},
			wantOK:    true,
		},
		{
			name:   "named id that is not open: refused",
			conts:  open("cont:a"),
			named:  []string{"cont:z"},
			wantOK: false,
		},
		{
			name:   "named id that is satisfied: refused",
			conts:  []Continuation{{ID: "cont:a", Status: ContinuationSatisfied}},
			named:  []string{"cont:a"},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := &State{Continuations: tc.conts}
			bound, ok := bindContinuations(state, tc.named, tc.blocked)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if tc.wantOK && (len(bound) != len(tc.wantBound) || (len(bound) > 0 && bound[0] != tc.wantBound[0])) {
				t.Errorf("bound = %v, want %v", bound, tc.wantBound)
			}
		})
	}
}

// TestIsSelfEcho proves an inbound whose message id matches an open outbound
// receipt is recognized as the task's own message, while a genuine reply is not.
func TestIsSelfEcho(t *testing.T) {
	t.Parallel()
	state := &State{Continuations: []Continuation{
		{ID: "cont:a", Status: ContinuationOpen, OutboundMessageID: "msg_out_1"},
	}}
	echo := Signal{Data: map[string]any{"payload": map[string]any{"message_id": "msg_out_1"}}}
	reply := Signal{Data: map[string]any{"payload": map[string]any{"message_id": "msg_in_2"}}}
	if !isSelfEcho(state, echo) {
		t.Error("a message id matching an outbound receipt must read as self-echo")
	}
	if isSelfEcho(state, reply) {
		t.Error("a genuine inbound reply must not read as self-echo")
	}
}

// TestFoldOperationOutcome pins the async failure run: placements return OK, so
// only the terminal operation signals may move this counter — completed resets,
// failed and indeterminate advance, canceled and non-operation signals do nothing.
func TestFoldOperationOutcome(t *testing.T) {
	t.Parallel()
	state := &State{}
	step := func(kind string) {
		foldOperationOutcome(state, Signal{Data: map[string]any{"kind": kind}})
	}
	step("operation.failed")
	step("operation.indeterminate")
	if state.OperationFailures != 2 {
		t.Fatalf("failures = %d, want 2", state.OperationFailures)
	}
	step("operation.canceled")
	step("external_event.received")
	if state.OperationFailures != 2 {
		t.Errorf("neutral signals must not move the run, got %d", state.OperationFailures)
	}
	step("operation.completed")
	if state.OperationFailures != 0 {
		t.Errorf("a completed operation must reset the run, got %d", state.OperationFailures)
	}
}
