package agent_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
)

// fakeEvidenceReader is a scripted inspect_evidence backend: it returns a fixed
// excerpt and counts how many times it was called, so a test can prove the loop
// honored the per-wake inspection bound.
type fakeEvidenceReader struct {
	mu      sync.Mutex
	calls   int
	excerpt agent.Excerpt
}

func (r *fakeEvidenceReader) Excerpt(_ context.Context, _ string, _ agent.InspectRequest) ([]agent.Excerpt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return []agent.Excerpt{r.excerpt}, nil
}

func (r *fakeEvidenceReader) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// excerptCompiler renders the staged inspection excerpts into the prompt, so a
// test can assert the text an inspection pulled actually reaches the replan.
type excerptCompiler struct{}

func (excerptCompiler) Compile(_ agent.Task, st agent.State, _ agent.Trigger) (shadway.Prompt, error) {
	var b strings.Builder
	for _, e := range st.Staging.Excerpts {
		b.WriteString(e.Text)
	}
	return shadway.Prompt{System: b.String()}, nil
}

// TestInspectThenAct proves the control loop: a plan that inspects evidence
// gets its excerpt staged, the loop recompiles and replans, and the excerpt
// text reaches the second plan — on the strength of which it acts.
func TestInspectThenAct(t *testing.T) {
	t.Parallel()
	reader := &fakeEvidenceReader{excerpt: agent.Excerpt{ArtifactID: "art_1", Text: "the balance is $7,401.49"}}
	plans := []agent.Plan{
		{Inspect: &agent.InspectRequest{EvidenceIDs: []string{"evd_1"}}, Next: agent.Directive{Kind: agent.DirectiveContinue}},
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone, Summary: "acted on the figure"}},
	}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.EvidenceReader = reader
		d.Compiler = excerptCompiler{}
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if reader.callCount() != 1 {
		t.Errorf("evidence reader called %d times, want 1", reader.callCount())
	}
	if h.planner.callCount() != 2 {
		t.Errorf("planner called %d times, want 2 (inspect round + action round)", h.planner.callCount())
	}
	prompts := h.planner.seenPrompts()
	if len(prompts) < 2 || !strings.Contains(prompts[1].System, "7,401.49") {
		t.Errorf("inspected excerpt did not reach the replan; second prompt = %q", promptAt(prompts, 1))
	}
	if got := executedNames(h.executor.calls()); len(got) != 1 || got[0] != "browser.cancel" {
		t.Errorf("executed actions = %v, want [browser.cancel]", got)
	}
}

// TestInspectMixedWithActionIsIgnored proves exclusivity: a plan that both
// inspects and acts cannot do both, so the inspection is dropped and the plan's
// action runs unchanged.
func TestInspectMixedWithActionIsIgnored(t *testing.T) {
	t.Parallel()
	reader := &fakeEvidenceReader{excerpt: agent.Excerpt{ArtifactID: "art_1", Text: "unused"}}
	plans := []agent.Plan{{
		Inspect: &agent.InspectRequest{EvidenceIDs: []string{"evd_1"}},
		Actions: []shadway.ProposedAction{{Name: "browser.cancel"}},
		Next:    agent.Directive{Kind: agent.DirectiveDone, Summary: "acted"},
	}}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{}, func(d *agent.Deps) {
		d.EvidenceReader = reader
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if reader.callCount() != 0 {
		t.Errorf("evidence reader called %d times, want 0 (inspection dropped)", reader.callCount())
	}
	if h.planner.callCount() != 1 {
		t.Errorf("planner called %d times, want 1", h.planner.callCount())
	}
	if got := executedNames(h.executor.calls()); len(got) != 1 || got[0] != "browser.cancel" {
		t.Errorf("executed actions = %v, want [browser.cancel]", got)
	}
}

// TestInspectStopsAtPerWakeBound proves the loop reads at most
// MaxInspectionsPerWake times in one wake, even if the planner keeps asking.
func TestInspectStopsAtPerWakeBound(t *testing.T) {
	t.Parallel()
	reader := &fakeEvidenceReader{excerpt: agent.Excerpt{ArtifactID: "art_1", Text: "x"}}
	inspect := func() agent.Plan {
		return agent.Plan{Inspect: &agent.InspectRequest{ArtifactID: "art_1"}, Next: agent.Directive{Kind: agent.DirectiveContinue}}
	}
	// Three inspection plans, then the script exhausts to Done. With a bound of
	// two, the first wake inspects twice and gives up; the next wake plans and
	// finishes.
	plans := []agent.Plan{inspect(), inspect(), inspect()}
	h := newHarnessWith(t, cancelTask(), plans, fixedClock{ref}, agent.Config{MaxInspectionsPerWake: 2}, func(d *agent.Deps) {
		d.EvidenceReader = reader
	})

	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q, want done", out.Status)
	}
	if reader.callCount() != 2 {
		t.Errorf("evidence reader called %d times, want 2 (the per-wake bound)", reader.callCount())
	}
}

func promptAt(prompts []shadway.Prompt, i int) string {
	if i >= len(prompts) {
		return ""
	}
	return prompts[i].System
}

func executedNames(reqs []channel.ExecuteRequest) []string {
	names := make([]string, 0, len(reqs))
	for _, r := range reqs {
		names = append(names, r.Action.Name)
	}
	return names
}
