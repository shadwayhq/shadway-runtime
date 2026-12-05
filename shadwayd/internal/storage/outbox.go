package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// AppendEvent writes one public event to the outbox in its own transaction. It is
// the standalone entry point for producers that have no larger write to join —
// a status change projected from a runtime wake, for instance. Producers that
// change other state in the same breath (mandate creation) append through the
// shared appendEvent helper inside their own transaction, so the event and its
// cause commit together.
func (s *Store) AppendEvent(ctx context.Context, ev outbox.Event) error {
	if err := s.checkDurable(ctx, "event", ev.Data); err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		_, err := appendEvent(ctx, q, ev)
		return err
	})
}

// appendEvent is the transaction-scoped outbox write shared by AppendEvent and the
// compound writes that emit an event alongside other state. It reports whether a
// new row was written; false means the append was an idempotent no-op because this
// source change was already recorded (an at-least-once producer's retry).
//
// It checks the dedupe key before taking a sequence number, so a normal retry
// appends nothing and wastes no number. Two producers racing can both pass that
// check; the ON CONFLICT guard in InsertEvent lets only one win. The loser already
// took a number, so that number is wasted and the mandate's sequence has a gap.
// That is expected: sequence numbers always increase but can have gaps.
func appendEvent(ctx context.Context, q *sqlcgen.Queries, ev outbox.Event) (bool, error) {
	if err := ev.Validate(); err != nil {
		return false, err
	}
	exists, err := q.EventExistsByDedupe(ctx, sqlcgen.EventExistsByDedupeParams{
		MandateID: ev.MandateID, DedupeKey: ev.DedupeKey,
	})
	if err != nil {
		return false, fmt.Errorf("storage: check event dedupe for %s: %w", ev.MandateID, err)
	}
	if exists {
		return false, nil
	}

	seq, err := q.AllocateEventSequence(ctx, ev.MandateID)
	if err != nil {
		return false, fmt.Errorf("storage: allocate event sequence for %s: %w", ev.MandateID, err)
	}
	eventID := ids.New("evt")
	_, err = q.InsertEvent(ctx, sqlcgen.InsertEventParams{
		ID:         eventID,
		OrgID:      ev.OrgID,
		Mode:       ev.Mode,
		MandateID:  ev.MandateID,
		Sequence:   seq,
		Type:       string(ev.Type),
		Data:       ev.Data,
		OccurredAt: ev.OccurredAt,
		DedupeKey:  ev.DedupeKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent producer inserted this exact source change between our
		// pre-check and our insert. The event exists; our append is a no-op.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: insert event for %s: %w", ev.MandateID, err)
	}
	if err := q.EnqueueWebhookDeliveries(ctx, sqlcgen.EnqueueWebhookDeliveriesParams{
		EventID: eventID, OrgID: ev.OrgID, Mode: ev.Mode, EventType: string(ev.Type),
	}); err != nil {
		return false, fmt.Errorf("storage: enqueue webhook deliveries for %s: %w", eventID, err)
	}
	if err := enqueueNotifications(ctx, q, eventID, ev); err != nil {
		return false, err
	}
	return true, nil
}
