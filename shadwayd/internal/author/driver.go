package author

import (
	"context"
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ChangeDriver runs a person's changes to an action: the author rewrites the
// action as they asked and, when both gates pass, publishes it in their name.
// A change that names no action makes a new one.
type ChangeDriver struct{ a *Author }

var _ operation.LoopDriver = (*ChangeDriver)(nil)

// NewChangeDriver builds the change driver. A nil author fails every change
// as not set up, so a person who asks is told rather than left waiting.
func NewChangeDriver(a *Author) *ChangeDriver { return &ChangeDriver{a: a} }

// Kind names the operations this driver runs.
func (d *ChangeDriver) Kind() string { return service.ChangeKind }

// Mode is ModeLoop.
func (d *ChangeDriver) Mode() operation.Mode { return operation.ModeLoop }

// Drive makes the change and settles with what changed.
func (d *ChangeDriver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if err := h.Transition(ctx, storage.OpRunning, "changing"); err != nil {
			return err
		}
	}
	var b service.ChangeBounds
	if err := json.Unmarshal(op.Bounds, &b); err != nil {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "The change could not be read.", nil)
	}
	if d.a == nil {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeUnavailable), "Changing actions is not set up on this deployment.", nil)
	}
	res, err := d.a.Author(ctx, Request{
		OrgID: op.OrgID, Mode: op.Mode, Task: b.Message, CapabilityID: b.CapabilityID, ActorID: b.ActorID, OperationID: op.ID,
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeUnavailable), "The action could not be changed: "+err.Error(), nil)
	}
	if !res.Published {
		lead := "Nothing was changed. "
		if b.CapabilityID == "" {
			lead = "No action was made. "
		}
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeRejected), lead+res.Reason, nil)
	}
	out := service.ChangeOutcome{Revision: res.Revision.Revision.Revision, Summary: res.Summary}
	if b.CapabilityID == "" {
		out.CapabilityID = res.Revision.Capability.ID
	}
	outcome, _ := json.Marshal(out)
	return h.Settle(ctx, storage.OpCompleted, "", res.Summary, outcome)
}
