package runtimeadapt

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Controller is the runtime's agent.Controller backed by the mandate's command
// state. The API writes a pause request or a cancel onto the mandate; the loop
// reads it here at the top of each wake and stops at that durable boundary. Reading
// only between wakes — never mid-action — is what makes an out-of-band command safe.
type Controller struct {
	db *storage.Store
}

var _ agent.Controller = (*Controller)(nil)

// NewController binds the runtime's Controller port to a storage.Store.
func NewController(db *storage.Store) *Controller {
	return &Controller{db: db}
}

// Check implements agent.Controller. It reports the mandate's pending command: a
// pause request stops the run at a resumable boundary, and a canceled status ends
// it for good. Cancel is a terminal status the command path already wrote, so the
// verdict reads it directly rather than a separate flag.
//
// It runs inside a DBOS step, so it must be idempotent and free of side effects —
// it only reads, so it is both.
func (c *Controller) Check(ctx context.Context, taskID string) (agent.Control, error) {
	tc, err := c.db.GetTaskControl(ctx, taskID)
	if err != nil {
		return agent.Control{}, err
	}
	return agent.Control{
		PauseRequested: tc.PauseRequested || tc.BillingBlocked,
		StopOperations: tc.BillingBlocked,
		Canceled:       tc.Status == string(gen.MandateStatusCanceled),
	}, nil
}
