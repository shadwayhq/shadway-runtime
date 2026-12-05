package mailbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// settleDelay is how long after an attempt the sent-mail search is trusted to
// SEE a landed send. Inside the window, absence proves nothing (mailbox
// search indexing lags the send itself) and reconciliation answers unknown;
// beyond it, absence is honest evidence of refutation.
const settleDelay = 10 * time.Minute

// reconciler is the checking half of the binding: invoked by the proxy on
// every ambiguous send outcome (indeterminate result, channel error) and on
// clean successes under VerifyReadAfterWrite. It answers with what is TRUE,
// not what the transport said: the send record names what was attempted, the
// mailbox's own sent folder says whether it exists.
//
// It shares the channel's ports (same mailers, same store) because checking
// an effect needs the same access performing it did — which is why
// reconciliation lives channel-side at all.
type reconciler struct {
	mailers map[string]mailer
	store   SendStore
	clock   shadway.Clock
}

var _ shadway.Reconciler = (*reconciler)(nil)

func (r *reconciler) Reconcile(ctx context.Context, ex shadway.Execution, transport shadway.Result, execErr error) (shadway.Observation, error) {
	// Reads verify themselves: a successful read IS the evidence, and a failed
	// read has no effect to wonder about.
	if ex.Action.Name == ActionReadThread {
		return shadway.Observation{
			Status:   shadway.ObservationConfirmed,
			Evidence: "a read has no external effect; its response is its own verification",
		}, nil
	}

	acct, err := ParseRef(ex.Credentials.Ref)
	if err != nil {
		return shadway.Observation{}, err
	}
	m, ok := r.mailers[acct.Toolkit]
	if !ok {
		return shadway.Observation{}, fmt.Errorf("mailbox: no mailer for toolkit %q", acct.Toolkit)
	}

	rec, err := r.store.GetSend(ctx, ex.IdempotencyKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// No intent record means the attempt died before dispatch was even
			// recorded — nothing can have landed.
			return shadway.Observation{
				Status:   shadway.ObservationRefuted,
				Evidence: "no send intent was recorded; the message cannot have been dispatched",
			}, nil
		}
		return shadway.Observation{}, err
	}

	// A captured message id is checked by a direct read, which is consistent
	// as soon as the send returns. The search below lags by minutes, so on a
	// clean send it almost always answers unknown and costs the job a re-plan.
	if rec.MessageID != "" {
		found, err := m.FetchSent(ctx, acct, rec.MessageID)
		switch {
		case errors.Is(err, mail.ErrUnsupported):
			// This toolkit can only answer by search; fall through to it.
		case err != nil:
			// A failed read proves nothing either way: the send may well have
			// landed, so this is never refutation.
			return shadway.Observation{
				Status:   shadway.ObservationUnknown,
				Evidence: "sent-message read failed: " + err.Error(),
			}, nil
		case found == nil || found.MessageID != rec.MessageID:
			return shadway.Observation{
				Status:   shadway.ObservationUnknown,
				Evidence: "message " + rec.MessageID + " was read back but is not in the account's sent mail",
			}, nil
		default:
			return r.confirmed(ctx, rec, *found, "sent-message read found message "+rec.MessageID+" in sent mail"), nil
		}
	}

	found, probeErr := m.FindSent(ctx, acct, r.probe(rec))
	switch {
	case probeErr != nil:
		return shadway.Observation{
			Status:   shadway.ObservationUnknown,
			Evidence: "sent-mail probe failed: " + probeErr.Error(),
		}, nil

	case found != nil:
		return r.confirmed(ctx, rec, *found, "sent-mail probe found the message"), nil

	case r.clock.Now().After(rec.AttemptedAt.Add(settleDelay)):
		return shadway.Observation{
			Status:   shadway.ObservationRefuted,
			Evidence: fmt.Sprintf("sent-mail probe found nothing %s after the attempt", settleDelay),
		}, nil

	default:
		return shadway.Observation{
			Status:   shadway.ObservationUnknown,
			Evidence: "sent-mail probe found nothing, but the search-visibility window is still open",
		}, nil
	}
}

// confirmed promotes the record to the mailbox's receipt so replays return
// it. A failed promotion is tolerable: the observation is ledger-recorded,
// and a later replay just checks again. A clean send's record already holds
// the receipt, so the write is skipped rather than repeated on every check.
func (r *reconciler) confirmed(ctx context.Context, rec SendRecord, found SentReceipt, evidence string) shadway.Observation {
	before := rec
	rec.Status = SendSent
	rec.MessageID = found.MessageID
	if found.ThreadID != "" {
		rec.ThreadID = found.ThreadID
	}
	promoted := before.Status != rec.Status || before.MessageID != rec.MessageID || before.ThreadID != rec.ThreadID
	if promoted {
		if err := r.store.PutSend(ctx, rec); err != nil {
			evidence += " (send record promotion failed: " + err.Error() + ")"
		}
	}
	return shadway.Observation{
		Status:   shadway.ObservationConfirmed,
		Evidence: evidence,
		Output: map[string]any{
			"message_id": rec.MessageID,
			"thread_id":  rec.ThreadID,
		},
	}
}

// probe mirrors the channel's recovery probe (same inputs, same window).
func (r *reconciler) probe(rec SendRecord) SentProbe {
	var to string
	if len(rec.To) > 0 {
		to = rec.To[0]
	}
	return SentProbe{
		To:      to,
		Subject: rec.Subject,
		After:   rec.AttemptedAt.Add(-probeSkew),
		Before:  r.clock.Now().UTC().Add(probeSkew),
	}
}
