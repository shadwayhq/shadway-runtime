package browser

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime"
)

// reconciler answers the proxy's narrow question — "was this run placed?" —
// from the store alone. Placement is store-only (the channel never calls the
// vendor), so the intent record IS the effect: present means placed, absent
// means the attempt died before anything durable existed. How the run went is
// browser.get_run plus the browser.* signals, not reconciliation.
type reconciler struct {
	store RunStore
}

var _ shadway.Reconciler = (*reconciler)(nil)

func (r *reconciler) Reconcile(ctx context.Context, ex shadway.Execution, _ shadway.Result, _ error) (shadway.Observation, error) {
	// Reads and the idempotent cancel stamp verify themselves: their response is
	// the evidence, and a failure leaves no external effect to wonder about.
	if ex.Action.Name != ActionRun {
		return shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "a store read has no external effect; its response is its own verification",
		}, nil
	}

	rec, err := r.store.GetRun(ctx, ex.IdempotencyKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return shadway.Observation{
				Status:   shadway.ObservationRefuted,
				Evidence: "no run intent was recorded; the run cannot have been placed",
			}, nil
		}
		return shadway.Observation{}, err
	}
	return shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: runProof(rec),
		Output:   map[string]any{"run_id": rec.RunID},
	}, nil
}
