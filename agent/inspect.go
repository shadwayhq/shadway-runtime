package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
)

// compileAndRecord assembles a wake's prompt and records what the model is
// about to see. It is factored out of the Run loop because the inspect_evidence
// control tool recompiles mid-wake: each recompile needs its own recorded
// context (keyed by a distinct id) so the audit shows every prompt the model
// actually saw, not just the first. Compile is pure by the ContextCompiler
// contract, so calling it again over freshly staged excerpts is replay-safe.
func (a *Agent) compileAndRecord(ctx dbos.Context, task Task, state *State, trigger Trigger, contextID string, wake int, now time.Time) (shadway.Prompt, error) {
	prompt, err := a.deps.Compiler.Compile(task, *state, trigger)
	if err != nil {
		return shadway.Prompt{}, fmt.Errorf("agent: compile context (wake %d): %w", wake, err)
	}
	if a.deps.ContextRecorder != nil {
		cc := CompiledContext{ID: contextID, TaskID: task.ID, Wake: wake, Trigger: trigger, Prompt: prompt, At: now}
		if err := voidStep(ctx, func(c context.Context) error {
			return a.deps.ContextRecorder.RecordContext(c, cc)
		}); err != nil {
			return shadway.Prompt{}, fmt.Errorf("agent: record context (wake %d): %w", wake, err)
		}
	}
	return prompt, nil
}

// inspect handles one inspect_evidence round. It returns whether the caller
// should recompile and replan: true when excerpts were staged, false when the
// request cannot be honored and the loop should proceed with the plan as it
// stands. It never fails the run for a bad request — a malformed or unhonorable
// inspection is a model mistake to route around, not a durable error — so the
// error return is reserved for the evidence reader's own step failure.
//
// The request is refused (proceed=false) when there is no reader, when it is not
// exclusive (the plan also carries actions or a steering directive, which cannot
// both happen this cycle), when the per-wake bound is spent, or when it is
// malformed. Otherwise the excerpts are staged for the next compile.
func (a *Agent) inspect(ctx dbos.Context, task Task, state *State, plan Plan, wake, round int) (bool, error) {
	req := plan.Inspect
	if req.historical() {
		if !inspectExclusive(plan) || round >= a.cfg.MaxInspectionsPerWake || !req.Valid() {
			return false, nil
		}
		staged := stageHistory(*state, *req)
		if len(staged) == 0 {
			return false, nil
		}
		state.Staging.Inspected = append(state.Staging.Inspected, staged...)
		return true, nil
	}
	switch {
	case a.deps.EvidenceReader == nil:
		return false, nil
	case !inspectExclusive(plan):
		return false, nil
	case round >= a.cfg.MaxInspectionsPerWake:
		return false, nil
	case !req.Valid():
		return false, nil
	}

	excerpts, err := dbos.RunAsStep(ctx, func(c context.Context) ([]Excerpt, error) {
		return a.deps.EvidenceReader.Excerpt(c, task.ID, *req)
	})
	if err != nil {
		return false, fmt.Errorf("agent: inspect evidence (wake %d): %w", wake, err)
	}
	state.Staging.Excerpts = append(state.Staging.Excerpts, excerpts...)
	return true, nil
}

// inspectExclusive reports whether a plan's inspect request stands alone: no
// actions and no steering directive. Inspecting is a "read, then decide" step,
// so a plan that tries to inspect AND act, or inspect AND sleep, is contradictory
// — the runtime honors the plan's actions/directive and drops the inspection.
func inspectExclusive(plan Plan) bool {
	if len(plan.Actions) > 0 {
		return false
	}
	switch plan.Next.Kind {
	case "", DirectiveContinue:
		return true
	default:
		return false
	}
}

// inspectContextOperationID is the recorded-context id for the round-th
// recompile of a wake. It must differ from the wake's first compile id (and
// every other round's) so each recompiled prompt is its own audit row rather
// than a silent idempotent no-op onto the first.
func inspectContextOperationID(taskID string, wake, round int) string {
	return fmt.Sprintf("context:%d:%s:%d:inspect:%d", len(taskID), taskID, wake, round)
}

// maxInspectEventRefs bounds one historical inspect request.
const maxInspectEventRefs = 20

// stageHistory resolves a historical inspect request against the task's own
// history: every event of an item's attempts (and the waits they opened), or
// the named steps. Pure, since History is already in state.
func stageHistory(st State, req InspectRequest) []InspectedEvent {
	var out []InspectedEvent
	if req.ItemID != "" {
		mine := make(map[string]bool)
		for _, at := range st.Attempts {
			if at.ItemID == req.ItemID {
				mine[at.ExecutionEventID] = true
				if at.ReconciliationEventID != "" {
					mine[at.ReconciliationEventID] = true
				}
			}
		}
		it, _ := st.Plan.itemOf(req.ItemID)
		for i, ev := range st.History {
			inWindow := it.ID != "" && ev.Wake >= it.OpenedWake && (it.ClosedWake == 0 || ev.Wake <= it.ClosedWake) &&
				ev.EffectiveKind() == EventLoopNote && ev.Loop != nil && ev.Loop.Code == "await_signal"
			if mine[ev.ID] || inWindow {
				out = append(out, InspectedEvent{Index: historyHandle(st, i), Event: ev})
			}
		}
	}
	for _, ref := range req.EventRefs {
		if n, ok := shortIndex(ref, "e"); ok {
			if ev, ok := historyEvent(st, n); ok {
				out = append(out, InspectedEvent{Index: n, Event: ev})
			}
		}
	}
	return out
}
