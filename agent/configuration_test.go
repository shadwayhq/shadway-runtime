package agent_test

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

func TestConfigurationChangePreventsNextActionInSameWake(t *testing.T) {
	t.Parallel()
	allowed := cancelTask()
	tightened := cancelTask()
	tightened.Mandate.Allow = nil
	store := &scriptedTaskStore{memStore: &memStore{}, tasks: []agent.Task{allowed, allowed, allowed, tightened}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}, {Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}},
		{Next: agent.Directive{Kind: agent.DirectiveDone}},
	}
	h := newHarnessWith(t, allowed, plans, fixedClock{ref}, agent.Config{}, func(deps *agent.Deps) {
		deps.Store = store
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatal(err)
	}
	if calls := len(h.executor.calls()); calls != 1 {
		t.Fatalf("executor calls = %d, want only the action before the amendment", calls)
	}
	if calls := h.planner.callCount(); calls != 2 {
		t.Fatalf("planner calls = %d, want a fresh plan under the amended configuration", calls)
	}
}

func TestConfigurationChangeAtExecutionBoundaryDoesNotDispatch(t *testing.T) {
	t.Parallel()
	allowed := cancelTask()
	tightened := cancelTask()
	tightened.Mandate.Allow = nil
	store := &scriptedTaskStore{memStore: &memStore{}, tasks: []agent.Task{allowed, allowed, tightened}}
	plans := []agent.Plan{
		{Actions: []shadway.ProposedAction{{Name: "browser.cancel"}}, Next: agent.Directive{Kind: agent.DirectiveDone}},
		{Next: agent.Directive{Kind: agent.DirectiveDone}},
	}
	h := newHarnessWith(t, allowed, plans, fixedClock{ref}, agent.Config{}, func(deps *agent.Deps) {
		deps.Store = store
	})
	if _, err := h.start(t, "task-1").GetResult(); err != nil {
		t.Fatal(err)
	}
	if calls := len(h.executor.calls()); calls != 0 {
		t.Fatalf("executor calls = %d, want none after amendment", calls)
	}
}
