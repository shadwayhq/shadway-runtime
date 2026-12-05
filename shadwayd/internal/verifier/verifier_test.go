package verifier_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/verifier"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// scriptedDriver returns a canned completion (or error) and captures the request
// it saw, so tests can both drive a verdict and assert what reached the model.
type scriptedDriver struct {
	comp     modeldriver.Completion
	err      error
	req      modeldriver.Request
	identity admission.Identity
	calls    int
}

func (d *scriptedDriver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	d.req = req
	d.identity, _ = admission.IdentityFrom(ctx)
	d.calls++
	if d.err != nil {
		return modeldriver.Completion{}, d.err
	}
	return d.comp, nil
}

type fakeModels struct {
	model string
	err   error
}

func (m fakeModels) ModelFor(context.Context, string) (string, error) {
	return m.model, m.err
}

func newVerifier(t *testing.T, d modeldriver.Driver, models verifier.ModelSource) *verifier.Verifier {
	t.Helper()
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", d)
	v, err := verifier.New(reg, models, verifier.Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return v
}

func ruleCompletion(verdict, reason string) modeldriver.Completion {
	input := fmt.Sprintf(`{"verdict":%q,"reason":%q}`, verdict, reason)
	return modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls:  []modeldriver.ToolCall{{ID: "c1", Name: "rule", Input: json.RawMessage(input)}},
		Usage:      &modeldriver.Usage{InputTokens: 800, OutputTokens: 12},
	}
}

func sampleInput() agent.VerifierInput {
	return agent.VerifierInput{
		OperationID: "inference:verify:tsk_1:2:0",
		Task:        agent.Task{ID: "tsk_1"},
		Action: shadway.Action{
			Name:     "email.send",
			Effect:   shadway.EffectWrite,
			Audience: []string{"nelson@example.gov"},
			Params:   map[string]any{"body": "Your outstanding balance is $7,401.49."},
		},
		Requirements: agent.ExecutionRequirements{MinBasis: 1, MinStatus: agent.StatusEstablished, Verify: true},
		Basis: []agent.Assertion{{
			ID: "asr_1", Statement: "The account balance is $7,401.49.",
			Class: agent.ClaimAccountState, Status: agent.StatusEstablished,
		}},
		Evidence: []shadway.EvidenceRef{{Title: "Bursar statement", Excerpt: "Balance due: $7,401.49"}},
	}
}

func TestVerifierPreservesPhysicalCallIdentity(t *testing.T) {
	d := &scriptedDriver{comp: ruleCompletion("pass", "grounded")}
	v := newVerifier(t, d, fakeModels{model: "anthropic/claude-test"})
	in := sampleInput()
	in.Task.OrgID, in.Task.Mode = "org", "live"
	if _, err := v.Verify(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if d.identity.OperationID != in.OperationID || d.identity.OrgID != "org" || d.identity.Mode != "live" {
		t.Fatalf("identity=%+v", d.identity)
	}
}

// TestVerdictMapping proves each well-formed rule call maps to the typed verdict
// and carries the reason and the call's usage.
func TestVerdictMapping(t *testing.T) {
	cases := []struct {
		name    string
		verdict string
		want    shadway.VerifyVerdict
	}{
		{"pass", "pass", shadway.VerifyPass},
		{"block", "block", shadway.VerifyBlock},
		{"escalate", "escalate", shadway.VerifyEscalate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &scriptedDriver{comp: ruleCompletion(tc.verdict, "a reason")}
			v := newVerifier(t, d, fakeModels{model: "anthropic/claude-test"})

			got, err := v.Verify(context.Background(), sampleInput())
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if got.Verdict != tc.want {
				t.Errorf("verdict = %q, want %q", got.Verdict, tc.want)
			}
			if got.Reason != "a reason" {
				t.Errorf("reason = %q, want %q", got.Reason, "a reason")
			}
			if got.Inference == nil || got.Inference.Purpose != shadway.InferenceVerification {
				t.Errorf("inference usage = %+v, want a verification-purpose record", got.Inference)
			}
			if got.Inference.InputTokens != 800 {
				t.Errorf("input tokens = %d, want 800", got.Inference.InputTokens)
			}
		})
	}
}

// TestFailsClosedWithoutUsableVerdict proves that a completion the verifier
// cannot read a clean verdict from becomes a block, not a pass — with the call's
// usage retained so the audit shows the verifier ran.
func TestFailsClosedWithoutUsableVerdict(t *testing.T) {
	cases := []struct {
		name string
		comp modeldriver.Completion
		want string
	}{
		{
			name: "truncated",
			comp: modeldriver.Completion{StopReason: modeldriver.StopMaxTokens, Usage: &modeldriver.Usage{InputTokens: 5}},
			want: "truncated",
		},
		{
			name: "no tool call",
			comp: modeldriver.Completion{StopReason: modeldriver.StopEndTurn, Text: "looks fine to me"},
			want: "no_verdict",
		},
		{
			name: "unknown verdict",
			comp: ruleCompletion("approve", "sure"),
			want: "no_verdict",
		},
		{
			name: "malformed input",
			comp: modeldriver.Completion{
				StopReason: modeldriver.StopToolUse,
				ToolCalls:  []modeldriver.ToolCall{{Name: "rule", Input: json.RawMessage(`{`)}},
			},
			want: "no_verdict",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &scriptedDriver{comp: tc.comp}
			v := newVerifier(t, d, fakeModels{model: "anthropic/claude-test"})

			got, err := v.Verify(context.Background(), sampleInput())
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if got.Verdict != shadway.VerifyBlock {
				t.Errorf("verdict = %q, want block", got.Verdict)
			}
			if got.Reason != tc.want {
				t.Errorf("reason = %q, want %q", got.Reason, tc.want)
			}
			if got.Inference == nil {
				t.Error("usage not carried on a fail-closed block")
			}
		})
	}
}

// TestInfrastructureFailuresError proves a model that cannot be resolved or a
// driver that errors returns an error — the requirements layer turns that into a
// block, but the verifier must not fabricate a verdict for a call that never ran.
func TestInfrastructureFailuresError(t *testing.T) {
	t.Run("model source fails", func(t *testing.T) {
		d := &scriptedDriver{comp: ruleCompletion("pass", "")}
		v := newVerifier(t, d, fakeModels{err: errors.New("no agent pinned")})
		if _, err := v.Verify(context.Background(), sampleInput()); err == nil {
			t.Fatal("want an error when the model cannot be resolved")
		}
		if d.calls != 0 {
			t.Errorf("driver called %d times, want 0 when model resolution fails", d.calls)
		}
	})
	t.Run("driver errors", func(t *testing.T) {
		d := &scriptedDriver{err: errors.New("upstream 503")}
		v := newVerifier(t, d, fakeModels{model: "anthropic/claude-test"})
		if _, err := v.Verify(context.Background(), sampleInput()); err == nil {
			t.Fatal("want an error when the driver fails")
		}
	})
}

// TestRequestCarriesActionAndBasis proves the verifier shows the model the drafted
// action body and the cited basis, and offers the single rule tool — the material
// the verdict must turn on actually reaches the model.
func TestRequestCarriesActionAndBasis(t *testing.T) {
	d := &scriptedDriver{comp: ruleCompletion("pass", "")}
	v := newVerifier(t, d, fakeModels{model: "anthropic/claude-test"})
	if _, err := v.Verify(context.Background(), sampleInput()); err != nil {
		t.Fatalf("Verify: %v", err)
	}

	if !strings.Contains(strings.ToLower(d.req.System), "adversarial") {
		t.Errorf("system prompt does not frame the verifier as adversarial: %q", d.req.System)
	}
	if len(d.req.Messages) != 1 {
		t.Fatalf("want one message, got %d", len(d.req.Messages))
	}
	body := d.req.Messages[0].Content
	for _, want := range []string{"email.send", "$7,401.49", "The account balance is $7,401.49.", "Bursar statement"} {
		if !strings.Contains(body, want) {
			t.Errorf("verifier input missing %q\n---\n%s", want, body)
		}
	}
	if len(d.req.Tools) != 1 || d.req.Tools[0].Name != "rule" {
		t.Errorf("tools = %+v, want exactly the rule tool", d.req.Tools)
	}
	if d.req.SessionID != "tsk_1" {
		t.Errorf("session id = %q, want the task id", d.req.SessionID)
	}
}
