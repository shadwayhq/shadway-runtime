package agent_test

import (
	"context"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

// consequenceResolver is a fake ProposalCompiler that compiles a proposal into
// an action and stamps a fixed consequence on it, standing in for the runtime
// compiler that assesses one from the action's spec. It carries the model fields
// through unchanged.
type consequenceResolver struct{ level shadway.ConsequenceLevel }

func (r consequenceResolver) Compile(_ context.Context, _ agent.Task, _ agent.State, p shadway.ProposedAction) (shadway.Action, error) {
	c := shadway.Consequence{Level: r.level}
	return shadway.Action{
		Name:              p.Name,
		Params:            p.Params,
		Basis:             p.Basis,
		IssueID:           p.IssueID,
		Cites:             p.Cites,
		InferenceSecurity: p.InferenceSecurity,
		Consequence:       &c,
	}, nil
}

// stagingReader is a fake EpistemicReader that stages a fixed set of assertions,
// so a test can give an action real basis to cite.
type stagingReader struct{ assertions []agent.Assertion }

func (r stagingReader) LoadWorkingSet(context.Context, string) (agent.EpistemicWorkingSet, agent.EpistemicStaging, error) {
	return agent.EpistemicWorkingSet{}, agent.EpistemicStaging{Assertions: r.assertions}, nil
}

// scriptedVerifier returns a fixed verdict and counts its calls.
type scriptedVerifier struct {
	mu      sync.Mutex
	verdict shadway.VerifyVerdict
	calls   int
}

func (v *scriptedVerifier) Verify(context.Context, agent.VerifierInput) (shadway.Verification, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	return shadway.Verification{Verdict: v.verdict, Reason: string(v.verdict)}, nil
}

func (v *scriptedVerifier) callCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// executionEvent returns the recorded event carrying the action's decision —
// action.executed when it ran, action.denied when the gateway or requirements
// layer refused it — or fails.
func executionEvent(t *testing.T, events []agent.Event) agent.Event {
	t.Helper()
	for _, e := range events {
		decided := e.Kind == agent.EventActionExecuted || e.Kind == agent.EventActionDenied
		if decided && e.Action.Name == "browser.cancel" {
			return e
		}
	}
	t.Fatal("no decision event recorded for browser.cancel")
	return agent.Event{}
}

// TestRequirementsDeniesUngroundedAction proves a high-consequence action with
// no sufficient basis is denied by the requirements layer, not executed.
func TestRequirementsDeniesUngroundedAction(t *testing.T) {
	t.Parallel()
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "tried"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = consequenceResolver{level: shadway.ConsequenceHigh}
	})

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := executedNames(h.executor.calls()); len(got) != 0 {
		t.Fatalf("executed %v, want nothing (denied for want of basis)", got)
	}
	ev := executionEvent(t, h.recorder.all())
	if ev.Decision.Verdict != shadway.Deny || ev.Decision.Reason != "requirements:insufficient_basis" {
		t.Errorf("decision = %+v, want deny requirements:insufficient_basis", ev.Decision)
	}
	if ev.Consequence == nil || ev.Consequence.Level != shadway.ConsequenceHigh {
		t.Errorf("consequence = %+v, want high", ev.Consequence)
	}
}

func TestProtectedDisclosureDoesNotBypassGrounding(t *testing.T) {
	t.Parallel()
	consequence := &shadway.Consequence{Level: shadway.ConsequenceHigh}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel", Params: map[string]any{"ssn": "identity_ssn"}}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "tried"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = pendingProtectedCompiler{consequence: consequence}
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := executedNames(h.executor.calls()); len(got) != 0 {
		t.Fatalf("executed %v, want grounding denial before protected approval", got)
	}
	ev := executionEvent(t, h.recorder.all())
	if ev.Decision.Verdict != shadway.Deny || ev.Decision.Reason != "requirements:insufficient_basis" {
		t.Fatalf("decision = %+v", ev.Decision)
	}
}

// TestVerifierBlocksGroundedAction proves that even a well-grounded
// high-consequence action is denied when the adversarial verifier blocks it.
func TestVerifierBlocksGroundedAction(t *testing.T) {
	t.Parallel()
	verifier := &scriptedVerifier{verdict: shadway.VerifyBlock}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel", Basis: []string{"asr_1"}}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "tried"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = consequenceResolver{level: shadway.ConsequenceHigh}
		d.EpistemicReader = stagingReader{assertions: []agent.Assertion{{ID: "asr_1", Status: agent.StatusEstablished}}}
		d.Verifier = verifier
	})

	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := executedNames(h.executor.calls()); len(got) != 0 {
		t.Fatalf("executed %v, want nothing (verifier blocked)", got)
	}
	if verifier.callCount() != 1 {
		t.Errorf("verifier called %d times, want 1", verifier.callCount())
	}
	ev := executionEvent(t, h.recorder.all())
	if ev.Decision.Verdict != shadway.Deny || ev.Decision.Reason != "verifier:block" {
		t.Errorf("decision = %+v, want deny verifier:block", ev.Decision)
	}
	if ev.Verification == nil || ev.Verification.Verdict != shadway.VerifyBlock {
		t.Errorf("verification = %+v, want block", ev.Verification)
	}
}

// TestVerifierPassesGroundedAction proves a grounded action the verifier clears
// executes normally, and its verification is recorded.
func TestVerifierPassesGroundedAction(t *testing.T) {
	t.Parallel()
	verifier := &scriptedVerifier{verdict: shadway.VerifyPass}
	plans := []agent.Plan{{
		Actions: []shadway.ProposedAction{{Name: "browser.cancel", Basis: []string{"asr_1"}}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "done"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.ActionCompiler = consequenceResolver{level: shadway.ConsequenceHigh}
		d.EpistemicReader = stagingReader{assertions: []agent.Assertion{{ID: "asr_1", Status: agent.StatusEstablished}}}
		d.Verifier = verifier
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if got := executedNames(h.executor.calls()); len(got) != 1 || got[0] != "browser.cancel" {
		t.Fatalf("executed %v, want [browser.cancel]", got)
	}
	ev := executionEvent(t, h.recorder.all())
	if ev.Verification == nil || ev.Verification.Verdict != shadway.VerifyPass {
		t.Errorf("verification = %+v, want pass", ev.Verification)
	}
}
