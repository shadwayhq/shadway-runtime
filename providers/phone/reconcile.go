package phone

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// reconciler is the checking half of the binding: invoked by the proxy on every
// ambiguous call outcome (indeterminate result, channel error) and on clean
// placements under VerifyReadAfterWrite. It answers a narrow question — "did
// Retell place this call?" — not "how did the call go". Disposition is
// phone.get_call plus ingress events; placement is what reconciliation and the
// no-redial floor turn on.
//
// It shares the channel's store because checking an effect needs the same access
// placing it did. It deliberately does NOT depend on a Retell list-by-metadata
// filter: an attempting record with no captured id is honestly unknown, never
// adopted on a guess.
type reconciler struct {
	client *retell.Client
	store  CallStore
}

var _ shadway.Reconciler = (*reconciler)(nil)

func (r *reconciler) Reconcile(ctx context.Context, ex shadway.Execution, _ shadway.Result, _ error) (shadway.Observation, error) {
	// Reads verify themselves: a successful read IS the evidence, and a failed
	// read has no effect to wonder about.
	if ex.Action.Name == ActionGetCall {
		return shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "a read has no external effect; its response is its own verification",
		}, nil
	}

	rec, err := r.store.GetCall(ctx, ex.IdempotencyKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// No intent record means the attempt died before the claim was even
			// written — nothing can have been placed.
			return shadway.Observation{
				Status:   shadway.ObservationRefuted,
				Evidence: "no call intent was recorded; the call cannot have been placed",
			}, nil
		}
		return shadway.Observation{}, err
	}

	switch rec.Status {
	case CallRejected:
		return shadway.Observation{
			Status:   shadway.ObservationRefuted,
			Evidence: "call was definitively rejected (" + rec.ErrorCode + ")",
		}, nil

	case CallRegistered:
		// Already promoted: the placement is real, adopted by the captured call id.
		return shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "phone://call/" + rec.ProviderCallID,
			Output:   map[string]any{"call_id": rec.ProviderCallID},
		}, nil

	case CallAttempting:
		// Claimed but no call id captured, and Retell offers no lookup we depend on,
		// so placement cannot be determined. Honest unknown — the planner decides.
		return shadway.Observation{
			Status:   shadway.ObservationUnknown,
			Evidence: "call intent recorded but no call id captured; placement cannot be determined",
		}, nil

	default:
		return shadway.Observation{}, fmt.Errorf("phone: call record %q has invalid status %q", rec.OperationID, rec.Status)
	}
}
