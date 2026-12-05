package recipebind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// MaxActionDepth bounds how deep actions may use other actions. Publish
// refuses a deeper tree; the runtime check is the backstop for a tree that
// grew through later publishes of the actions inside it.
const MaxActionDepth = 3

// childBackstop is how long a parent firing stays parked on a child action
// before it looks again on its own. The child's settle normally wakes it at
// once; this only covers a lost wake.
const childBackstop = time.Minute

// nesting is where a firing sits in a tree of actions using actions. It rides
// in the operation's bounds, so a takeover reads the same tree.
type nesting struct {
	// Depth is 0 for an action a job called and one more for each action
	// between it and the job.
	Depth int `json:"depth,omitempty"`
	// GrantedBy is the action the job was granted, whose grant covers every
	// write in the tree beneath it.
	GrantedBy string `json:"granted_by,omitempty"`
	// Chain is the capability ids from the job's action down to this one,
	// for the loop check.
	Chain []string `json:"chain,omitempty"`
}

// grant is the action name whose grant covers this firing's writes.
func (n nesting) grant(own string) string {
	if n.GrantedBy != "" {
		return n.GrantedBy
	}
	return own
}

// nestingOf reads a firing's place in the tree from its operation's bounds.
func nestingOf(op storage.Operation) nesting {
	var b struct {
		Nesting nesting `json:"nesting"`
	}
	if len(op.Bounds) > 0 {
		_ = json.Unmarshal(op.Bounds, &b)
	}
	return b.Nesting
}

// useAction runs another published action as a child firing under the same
// job and mandate. The child is placed once per step (a takeover finds the
// one it placed), runs on its own lease with its own journal, and has each of
// its writes judged as its own effect. The parent parks until it finishes.
func (l *liveIO) useAction(ctx context.Context, seq int, n recipe.Node, inputs map[string]any) (map[string]any, *halt) {
	if h := l.checkRunnable(ctx); h != nil {
		return nil, h
	}
	op := l.h.Op()
	key := fmt.Sprintf("recipe:%s:%d", op.ID, seq)
	child, err := l.d.store.GetOperationByExecutionKey(ctx, key)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		var h *halt
		if child, h = l.placeChild(ctx, key, n, inputs); h != nil {
			return nil, h
		}
	case err != nil:
		return nil, ioHalt(err)
	}
	if !storage.OperationTerminal(child.Status) {
		if err := l.led.flush(ctx); err != nil {
			return nil, ioHalt(err)
		}
		if err := l.h.ParkForChild(ctx, l.now().Add(childBackstop)); err != nil {
			return nil, ioHalt(err)
		}
		return nil, parked()
	}
	if child.Status != storage.OpCompleted {
		code := recipe.Code(child.ErrorCode)
		if child.Status == storage.OpIndeterminate {
			code = recipe.CodeUnknownOutcome
		}
		if code == "" || code == "canceled" {
			code = recipe.CodeRejected
		}
		return nil, failf(code, "Step %q ran %q, which did not finish: %s", n.ID, n.Action, child.ProgressSummary)
	}
	firing, err := l.d.store.GetRecipeFiring(ctx, child.ID)
	if err != nil {
		return nil, ioHalt(err)
	}
	out := map[string]any{}
	if len(firing.Outputs) > 0 {
		if err := json.Unmarshal(firing.Outputs, &out); err != nil {
			return nil, failf(recipe.CodeUnavailable, "Step %q could not read what %q returned.", n.ID, n.Action)
		}
	}
	if _, ok := out["summary"]; !ok {
		out["summary"] = child.ProgressSummary
	}
	return out, nil
}

// placeChild resolves the action a step names to its current published
// revision and places its firing.
func (l *liveIO) placeChild(ctx context.Context, key string, n recipe.Node, inputs map[string]any) (storage.Operation, *halt) {
	op := l.h.Op()
	if l.nest.Depth+1 >= MaxActionDepth {
		return storage.Operation{}, failf(recipe.CodeRejected, "Step %q runs %q, which would nest actions more than %d deep.", n.ID, n.Action, MaxActionDepth)
	}
	c, err := l.d.store.GetCapabilityByName(ctx, n.Action, op.OrgID, op.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Operation{}, failf(recipe.CodeBadInput, "Step %q runs %q, which is not a published action.", n.ID, n.Action)
	}
	if err != nil {
		return storage.Operation{}, ioHalt(err)
	}
	if c.Status == "archived" || c.BuiltIn {
		return storage.Operation{}, failf(recipe.CodeBadInput, "Step %q runs %q, which is not a published action.", n.ID, n.Action)
	}
	chain := append(slices.Clone(l.nest.Chain), l.firing.CapabilityID)
	if slices.Contains(chain, c.ID) {
		return storage.Operation{}, failf(recipe.CodeRejected, "Step %q runs %q, which is already running above it, so the actions would loop.", n.ID, n.Action)
	}
	// A step published against a contract version runs the newest
	// implementation of that contract, never a newer contract.
	var rev storage.CapabilityRevision
	if n.ActionContract > 0 {
		rev, err = l.d.store.LatestImplementation(ctx, c.ID, op.OrgID, op.Mode, n.ActionContract)
	} else {
		rev, err = l.d.store.GetCapabilityRevision(ctx, c.ID, op.OrgID, op.Mode, c.CurrentRevision)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Operation{}, failf(recipe.CodeBadInput, "Step %q runs contract version %d of %q, which no longer exists.", n.ID, n.ActionContract, n.Action)
	}
	if err != nil {
		return storage.Operation{}, ioHalt(err)
	}
	if rev.GraphHash == "" || rev.Kind != string(recipe.KindAction) {
		return storage.Operation{}, failf(recipe.CodeBadInput, "Step %q runs %q, which is not a published action.", n.ID, n.Action)
	}
	raw, err := json.Marshal(nonNilParams(inputs))
	if err != nil {
		return storage.Operation{}, failf(recipe.CodeBadInput, "Step %q could not encode the inputs for %q.", n.ID, n.Action)
	}
	bounds, err := json.Marshal(map[string]any{"nesting": nesting{
		Depth: l.nest.Depth + 1, GrantedBy: l.nest.grant(l.capName), Chain: chain,
	}})
	if err != nil {
		return storage.Operation{}, ioHalt(err)
	}
	if err := l.led.flush(ctx); err != nil {
		return storage.Operation{}, ioHalt(err)
	}
	child, _, err := l.d.store.PlaceRecipeFiring(ctx, storage.NewOperation{
		ExecutionKey: key, OrgID: op.OrgID, Mode: op.Mode,
		TaskID: op.TaskID, MandateID: op.MandateID, AgentID: op.AgentID,
		Kind: Kind, RunMode: storage.RunModeLoop, Objective: truncate(rev.Description, 2000),
		Prohibitions: op.Prohibitions, MaxSpendMinor: op.MaxSpendMinor, Bounds: bounds,
		RequestHash: requestHash(rev.ID, raw), ParentOperationID: op.ID,
	}, storage.NewRecipeFiring{
		CapabilityID: c.ID, CapabilityRevisionID: rev.ID, CapabilityName: c.Name, Inputs: raw,
	})
	if errors.Is(err, storage.ErrOperationLimit) {
		return storage.Operation{}, failf(recipe.CodeRejected, "Step %q could not start %q: the job has too many operations open.", n.ID, n.Action)
	}
	if err != nil {
		return storage.Operation{}, ioHalt(err)
	}
	return child, nil
}
