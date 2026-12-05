package agent

// Internal tests for the Phase 3 extraction. The golden files under testdata/
// were captured from the PRE-refactor assemblePrompt with these exact inputs;
// TestDefaultCompilerMatchesGolden proves the extraction changed nothing, byte
// for byte. Regenerating the goldens from current code would make the test
// circular — if DefaultCompiler's output must change deliberately, update the
// goldens in the same commit and say so.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
)

// goldenTask/goldenState mirror the capture harness inputs exactly. They cover
// every branch of the default prompt: goal, capabilities, allow, deny +
// prohibitions, both limits, all three history entry shapes (executed-ok,
// denied-with-note, action-less event note).
func goldenTask() Task {
	return Task{
		ID:     "task-golden",
		Family: "negotiate_price",
		Goal:   "get quotes from two suppliers and accept the cheaper one under $4.20",
		Grants: []shadway.Grant{
			{Capability: "email", CredentialRef: "cred-mail"},
			{Capability: "phone", CredentialRef: "cred-phone"},
		},
		Mandate: shadway.Mandate{
			Version:      3,
			Capabilities: []string{"email", "phone"},
			Allow: []shadway.Rule{
				{ID: "a1", Action: "email.send"},
				{ID: "a2", Action: "phone.call"},
				{ID: "a3", Action: "email.accept_offer", SpendBearing: true},
			},
			Deny:         []shadway.Rule{{ID: "d1", Action: "email.unsubscribe"}},
			Prohibitions: []string{"change_password"},
			Limits:       shadway.Limits{MaxSpendMinor: 420, MaxActions: 40},
		},
	}
}

func TestDefaultCompilerIncludesBoundedResultOutput(t *testing.T) {
	t.Parallel()
	st := State{History: []Event{{
		Action:   shadway.Action{Name: "email.read_thread"},
		Decision: shadway.Decision{Verdict: shadway.Allow},
		Result: &shadway.Result{OK: true, Output: map[string]any{
			"thread_id": "thread-1",
			"messages": []any{map[string]any{
				"body_text": "supplier says 3.80",
			}},
		}},
	}}}

	prompt, err := (DefaultCompiler{}).Compile(Task{ID: "task-1"}, st, Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	got := prompt.Messages[0].Content
	if !strings.Contains(got, `"thread_id":"thread-1"`) {
		t.Fatalf("read result missing from prompt: %q", got)
	}

	st.History[0].Result.Output["messages"] = []any{map[string]any{
		"body_text": strings.Repeat("x", maxEventNoteBytes*2),
	}}
	prompt, err = (DefaultCompiler{}).Compile(Task{ID: "task-1"}, st, Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	got = prompt.Messages[0].Content
	if len(got) > maxEventNoteBytes+100 {
		t.Fatalf("rendered result is not bounded: %d bytes", len(got))
	}
}

func TestDefaultCompilerBoundsHistoryButKeepsSemanticState(t *testing.T) {
	st := State{
		World:          WorldState{Facts: []Fact{{Key: "supplier.quote", Value: "390", Status: FactVerified, Source: "evd_1"}}},
		Commitments:    []Commitment{{ID: "c1", Description: "reply Friday", Status: CommitmentActive}},
		Counterparties: []Counterparty{{ID: "p1", DisplayName: "Supplier", Negotiation: NegotiationNegotiating}},
	}
	for i := 0; i < defaultHistoryWindow+10; i++ {
		st.History = append(st.History, Event{Note: fmt.Sprintf("event-%d", i)})
	}
	prompt, err := DefaultCompiler{}.Compile(Task{ID: "task-1"}, st, Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt.Messages) != defaultHistoryWindow+1 {
		t.Fatalf("messages = %d", len(prompt.Messages))
	}
	if strings.Contains(prompt.Messages[0].Content, "event-0") {
		t.Fatal("old history was not clipped")
	}
	for _, want := range []string{"supplier.quote", "reply Friday", "Supplier"} {
		if !strings.Contains(prompt.System, want) {
			t.Fatalf("system missing %q", want)
		}
	}
}

func TestDefaultCompilerRendersProtectedInventoryAsAliasesOnly(t *testing.T) {
	t.Parallel()
	st := State{
		ProtectedInventory: []ProtectedRef{
			{Alias: "identity_ssn", Kind: "ssn", Exposure: "execution_only", VerifiedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)},
			{Alias: "aetna_member_id", Kind: "insurance_member_id", Exposure: "masked"},
		},
	}
	prompt, err := DefaultCompiler{}.Compile(Task{ID: "task-1"}, st, Trigger{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Protected inventory", "identity_ssn", "ssn", "execution_only", "aetna_member_id", "verified 2026-03-01"} {
		if !strings.Contains(prompt.System, want) {
			t.Fatalf("system missing %q", want)
		}
	}
	// The inventory instructs the model to pass an alias, never a raw value.
	if !strings.Contains(prompt.System, "pass an alias") {
		t.Fatal("inventory did not tell the model to pass an alias")
	}
}

func TestClipPreservesUTF8(t *testing.T) {
	t.Parallel()
	got := clip([]byte("ab🙂cd"), 4)
	if !utf8.Valid(got) {
		t.Fatalf("clip produced invalid UTF-8: %q", got)
	}
	if string(got) != "ab…(truncated)" {
		t.Fatalf("clip = %q", got)
	}
}

func TestDefaultCompilerExplainsTemporalPolicy(t *testing.T) {
	t.Parallel()
	task := Task{Mandate: shadway.Mandate{Limits: shadway.Limits{PerCapability: []shadway.CapabilityLimit{{
		Capability: "phone",
		Quiet: &shadway.QuietHours{
			StartMinute: 9 * 60,
			EndMinute:   17 * 60,
			TimeZone:    "America/New_York",
			Days:        []time.Weekday{time.Monday, time.Tuesday},
		},
	}}}}}
	now := time.Date(2026, 8, 10, 12, 30, 0, 0, time.UTC)
	state := State{History: []Event{{
		Action: shadway.Action{Name: "phone.call"},
		Decision: shadway.Decision{
			Verdict: shadway.Deny,
			Reason:  "outside_quiet_hours",
			RetryAt: time.Date(2026, 8, 10, 13, 0, 0, 0, time.UTC),
		},
	}}}
	prompt, err := (DefaultCompiler{}).Compile(task, state, Trigger{At: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"America/New_York", "Monday, Tuesday", "now Mon 2026-08-10 08:30 EDT"} {
		if !strings.Contains(prompt.System, want) {
			t.Errorf("system prompt missing %q:\n%s", want, prompt.System)
		}
	}
	if !strings.Contains(prompt.Messages[0].Content, "retry at 2026-08-10T13:00:00Z") {
		t.Fatalf("event does not expose retry time: %q", prompt.Messages[0].Content)
	}
}

func goldenState() State {
	ok := true
	return State{
		Spent:       120,
		ActionCount: 3,
		History: []Event{
			{Wake: 0, Action: shadway.Action{Name: "email.send"}, Decision: shadway.Decision{Verdict: shadway.Allow, Reason: "allowed"}, Result: &shadway.Result{OK: ok}},
			{Wake: 1, Action: shadway.Action{Name: "email.accept_offer"}, Decision: shadway.Decision{Verdict: shadway.Deny, Reason: "undeclared_spend"}, Note: "denied: undeclared_spend"},
			{Wake: 2, Note: "external event: email.received (thread-9) {\"snippet\":\"$3.90 works\"}"},
		},
	}
}

func TestDefaultCompilerMatchesGolden(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		trigger Trigger
	}{
		// Initial, continue, and timer wakes carry nothing trigger-specific and all
		// render as "plain". An input wake sets the input_provided flag; an event
		// wake hydrates the triggering event into the prompt and flags trigger=event.
		{"plain", Trigger{Kind: TriggerInitial, Wake: 3}},
		{"plain", Trigger{Kind: TriggerContinue, Wake: 3}},
		{"plain", Trigger{Kind: TriggerTimer, Wake: 3}},
		{"event", Trigger{Kind: TriggerEvent, Wake: 3, Signal: &Signal{Data: map[string]any{
			"kind":            "email.received",
			"correlation_key": "thread:t_9",
			"payload":         map[string]any{"from": "alex@brightline.example", "body_text": "What's this regarding?"},
		}}}},
		{"input_provided", Trigger{Kind: TriggerInput, Wake: 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/"+string(tc.trigger.Kind), func(t *testing.T) {
			want, err := os.ReadFile("testdata/golden_" + tc.name + ".json")
			if err != nil {
				t.Fatalf("read golden: %v", err)
			}
			got, err := DefaultCompiler{}.Compile(goldenTask(), goldenState(), tc.trigger)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			b, err := json.MarshalIndent(got, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != string(want) {
				t.Errorf("DefaultCompiler output diverged from the pre-refactor golden.\ngot:\n%s\nwant:\n%s", b, want)
			}
		})
	}
}

// TestStateLayeredZeroValueRoundTrip pins the compatibility promise: a State
// with no layered fields serializes without them (a pre-Phase-3 consumer sees
// no new keys), and a populated one round-trips losslessly through JSON — the
// persistence path the existing Store uses.
func TestStateLayeredZeroValueRoundTrip(t *testing.T) {
	t.Parallel()

	plain, err := json.Marshal(State{Status: StatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"world", "commitments", "working"} {
		if jsonHasKey(t, plain, key) {
			t.Errorf("zero-value State serialized layered key %q; pre-Phase-3 rows must be unchanged", key)
		}
	}

	full := State{
		Status: StatusRunning,
		World: WorldState{Facts: []Fact{{
			Key: "supplier_a.quote_minor", Value: float64(390), Status: FactAsserted,
			Source: "thread-9",
		}}},
		Commitments: []Commitment{{
			ID: "c1", Description: "answer supplier B by Friday", Party: "supplier-b",
			Direction: CommitmentMade,
		}},
		Working: WorkingState{Plan: "accept A unless B beats it", AwaitingNote: "waiting on B"},
	}
	b, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var back State
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if len(back.World.Facts) != 1 || back.World.Facts[0].Key != "supplier_a.quote_minor" ||
		back.World.Facts[0].Status != FactAsserted || back.World.Facts[0].Value != float64(390) {
		t.Errorf("WorldState did not round-trip: %+v", back.World)
	}
	if len(back.Commitments) != 1 || back.Commitments[0].Direction != CommitmentMade {
		t.Errorf("Commitments did not round-trip: %+v", back.Commitments)
	}
	if back.Working.Plan != full.Working.Plan || back.Working.AwaitingNote != full.Working.AwaitingNote {
		t.Errorf("WorkingState did not round-trip: %+v", back.Working)
	}
}

func jsonHasKey(t *testing.T, b []byte, key string) bool {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	_, ok := m[key]
	return ok
}
