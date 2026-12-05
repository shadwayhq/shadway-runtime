package actionsbind

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/author"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ActionMake asks Shadway to make an action, and MakeKind is the operation
// it runs as.
const (
	ActionMake = "actions.make"
	MakeKind   = "actions.make"
)

// makeBounds is what a job asked to be made, kept in its operation's bounds.
type makeBounds struct {
	Task string `json:"task"`
	Why  string `json:"why"`
}

// made is a make operation's outcome.
type made struct {
	Action          string `json:"action"`
	ContractVersion int32  `json:"contract_version"`
	// Added is false when the action reaches beyond the job: it is published
	// for the workspace, but this job must ask before it can use it.
	Added   bool   `json:"added"`
	Summary string `json:"summary,omitempty"`
}

// makeAction places a make operation. Making an action is slow (a model writes it
// and the checks may send it back several times), so the job is woken with
// the result rather than waiting on the call.
func (c *Channel) makeAction(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	var b makeBounds
	b.Task, _ = ex.Action.Params["task"].(string)
	b.Why, _ = ex.Action.Params["why"].(string)
	b.Task, b.Why = strings.TrimSpace(b.Task), strings.TrimSpace(b.Why)
	if b.Task == "" || b.Why == "" {
		return refused(channel.ErrCodeInvalidParams), nil
	}
	tm, err := c.store.LoadMandateForTask(ctx, j.taskID)
	if err != nil {
		return shadway.Result{}, err
	}
	bounds, err := json.Marshal(b)
	if err != nil {
		return shadway.Result{}, fmt.Errorf("actionsbind: encode make: %w", err)
	}
	op, _, err := c.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: ex.IdempotencyKey, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: j.taskID, MandateID: tm.MandateID, AgentID: tm.AgentID,
		Kind: MakeKind, RunMode: storage.RunModeLoop, Objective: truncate(b.Task, 2000),
		Bounds: bounds, RequestHash: hashOf(bounds),
		ParentOperationID: ex.ParentOperationID, OriginInvocationID: ex.OriginInvocationID,
	})
	if err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{
		OK:     true,
		Output: map[string]any{"operation": op.ID, "status": op.Status},
		OutputLabels: map[string]shadway.SecurityLabel{
			"operation": trusted(), "status": trusted(),
		},
		Operation: &shadway.OperationPlacement{ID: op.ID, Kind: ActionMake, Status: op.Status},
	}, nil
}

// Maker writes, checks and publishes an action.
type Maker interface {
	Author(ctx context.Context, r author.Request) (author.Result, error)
}

// MakeDriver runs make operations: it has the author make the action, then
// adds it to the job when it is within the job's reach.
type MakeDriver struct {
	store *storage.Store
	maker Maker
}

var _ operation.LoopDriver = (*MakeDriver)(nil)

// NewMakeDriver builds the make driver. A nil maker fails every make as not
// set up, so a job that asks is told rather than left waiting.
func NewMakeDriver(store *storage.Store, maker Maker) *MakeDriver {
	return &MakeDriver{store: store, maker: maker}
}

// Kind names the operations this driver runs.
func (d *MakeDriver) Kind() string { return MakeKind }

// Mode is ModeLoop.
func (d *MakeDriver) Mode() operation.Mode { return operation.ModeLoop }

// Drive makes the action and settles with what was made.
func (d *MakeDriver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if err := h.Transition(ctx, storage.OpRunning, "making"); err != nil {
			return err
		}
	}
	var b makeBounds
	if err := json.Unmarshal(op.Bounds, &b); err != nil {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "The request could not be read.", nil)
	}
	if d.maker == nil {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeUnavailable), "Making actions is not set up on this deployment.", nil)
	}
	m, err := d.store.GetMandate(ctx, op.MandateID, op.OrgID, op.Mode)
	if err != nil {
		return err
	}
	// The action is published in the name of the person who started the job,
	// as the job's other work is done in theirs.
	res, err := d.maker.Author(ctx, author.Request{
		OrgID: op.OrgID, Mode: op.Mode, Task: b.Task, Why: b.Why, ActorID: m.CreatedBy, MandateID: op.MandateID, OperationID: op.ID,
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeUnavailable), "The action could not be made: "+err.Error(), nil)
	}
	if !res.Published {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeRejected), "No action was made. "+res.Reason, nil)
	}
	out := made{Action: res.Name, ContractVersion: res.Revision.Revision.ContractVersion, Summary: res.Summary}
	// The job's feed says it made the action, at the time it was published.
	if err := d.store.RecordActionMade(ctx, op.OrgID, op.Mode, op.MandateID, op.ID, res.Name, res.Revision.Revision, res.Revision.Revision.CreatedAt); err != nil {
		return err
	}
	var authority gen.Authority
	if len(m.Authority) > 0 {
		if err := json.Unmarshal(m.Authority, &authority); err != nil {
			return fmt.Errorf("actionsbind: decode authority of %s: %w", op.MandateID, err)
		}
	}
	cand, ok := candidate(storage.ActionCandidate{Name: res.Name, Revision: res.Revision.Revision})
	if ok && fits(cand, authority.Reach) {
		if err := d.store.AddTaskAction(ctx, op.TaskID, op.OrgID, op.Mode, res.Revision.Capability.ID, res.Name, out.ContractVersion); err != nil {
			return err
		}
		out.Added = true
	}
	outcome, _ := json.Marshal(out)
	return h.Settle(ctx, storage.OpCompleted, "", madeSummary(out), outcome)
}

func madeSummary(m made) string {
	s := fmt.Sprintf("Made the action %s.", m.Action)
	if m.Summary != "" {
		s += " " + m.Summary
	}
	if m.Added {
		return s + " It is one of this job's tools from its next step."
	}
	return s + " It uses apps or makes changes outside this job's reach; ask with actions.request before using it."
}
