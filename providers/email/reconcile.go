package email

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// reconciler is the checking half of the binding: invoked by the proxy on every
// ambiguous send outcome (indeterminate result, channel error) and on clean
// successes under VerifyReadAfterWrite. It answers a narrow question — "did
// Resend accept this send?" — not "was it delivered". Delivery disposition is
// email.get_delivery plus ingress events; acceptance is what reconciliation and
// the idempotency floor turn on.
//
// It shares the channel's ports because checking an effect needs the same
// access performing it did. The retrieve call doubles as an RFC-ID enrichment
// opportunity: a record sent but still missing its Message-ID gets it filled
// here.
type reconciler struct {
	client *resend.Client
	store  SendStore
	clock  shadway.Clock
}

var _ shadway.Reconciler = (*reconciler)(nil)

func (r *reconciler) Reconcile(ctx context.Context, ex shadway.Execution, _ shadway.Result, _ error) (shadway.Observation, error) {
	// Reads verify themselves: a successful read IS the evidence, and a failed
	// read has no effect to wonder about.
	if ex.Action.Name == ActionGetDelivery {
		return shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "a read has no external effect; its response is its own verification",
		}, nil
	}

	apiKey := ex.Credentials.Secret
	rec, err := r.store.GetSend(ctx, ex.IdempotencyKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// No intent record means the attempt died before the claim was even
			// written — nothing can have been dispatched.
			return shadway.Observation{
				Status:   shadway.ObservationRefuted,
				Evidence: "no send intent was recorded; the message cannot have been dispatched",
			}, nil
		}
		return shadway.Observation{}, err
	}

	switch rec.Status {
	case SendRejected:
		return shadway.Observation{
			Status:   shadway.ObservationRefuted,
			Evidence: "send was definitively rejected (" + rec.ErrorCode + ")",
		}, nil

	case SendSent:
		// Already promoted: the send is real. Use the retrieve call to enrich a
		// missing RFC Message-ID, but a failed enrich does not un-confirm it.
		return r.confirm(ctx, apiKey, rec), nil

	case SendAttempting:
		// No id was captured, and Resend offers no lookup by idempotency key, so
		// acceptance cannot be determined. Honest unknown — the planner decides.
		return shadway.Observation{
			Status:   shadway.ObservationUnknown,
			Evidence: "send intent recorded but no message id captured; acceptance cannot be determined",
		}, nil

	default:
		return shadway.Observation{}, fmt.Errorf("email: send record %q has invalid status %q", rec.IdempotencyKey, rec.Status)
	}
}

// confirm reports a promoted send as confirmed, enriching the RFC Message-ID
// from Resend when the record still lacks it. The retrieve is best-effort: the
// send is already known real from its captured id.
func (r *reconciler) confirm(ctx context.Context, apiKey string, rec SendRecord) shadway.Observation {
	output := map[string]any{"message_id": rec.MessageID}
	if rec.RFCMessageID == "" {
		if email, err := r.client.GetEmail(ctx, apiKey, rec.MessageID); err == nil {
			if rfc := canonicalMessageID(email.MessageID); rfc != "" {
				rec.RFCMessageID = rfc
				// A failed promotion is tolerable: the observation is ledger-recorded
				// and a later reconcile enriches again.
				_ = r.store.PutSend(ctx, rec)
			}
		}
	}
	if rec.RFCMessageID != "" {
		output["rfc_message_id"] = rec.RFCMessageID
	}
	return shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: "email://message/" + rec.MessageID,
		Output:   output,
	}
}
