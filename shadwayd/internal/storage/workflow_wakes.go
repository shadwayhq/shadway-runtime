package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Maximum delay between delivery attempts of one wake. A wake whose workflow
// does not exist yet (a webhook racing its run's start) retries quickly at
// first and then settles at this pace rather than spinning.
const maxWorkflowWakeBackoff = 5 * time.Minute

// ErrWakeSkipped, returned by a deliver func, leaves the wake exactly as it
// was (no attempt recorded, no backoff) for another deliverer to take. Several
// deliverers share one table, and one that does not own a wake must not delay
// it for the one that does. A skipped wake stays at the head of the queue, so
// a deliverer that skips must not treat a full batch as progress.
var ErrWakeSkipped = errors.New("storage: wake skipped")

// WorkflowWake is one message for a waiting durable run, recorded by a process
// that cannot send it itself. Payload is the JSON of the signal.
type WorkflowWake struct {
	WorkflowID     string
	Topic          string
	IdempotencyKey string
	Payload        []byte
	// Attempts is how many deliveries already failed; set on claimed wakes.
	Attempts int
}

// EnqueueWorkflowWake records a wake for a worker to deliver and, through the
// table's trigger, notifies workers at commit. A repeat of the same
// (workflow, topic, idempotency key) is absorbed. The payload passes the leak
// guard like every other durable sink.
func (s *Store) EnqueueWorkflowWake(ctx context.Context, w WorkflowWake) error {
	if err := s.checkDurable(ctx, "workflow_wakes", w.Payload); err != nil {
		return err
	}
	if err := s.q.EnqueueWorkflowWake(ctx, sqlcgen.EnqueueWorkflowWakeParams{
		WorkflowID: w.WorkflowID, Topic: w.Topic, IdempotencyKey: w.IdempotencyKey, Payload: w.Payload,
	}); err != nil {
		return fmt.Errorf("storage: enqueue wake for %s: %w", w.WorkflowID, err)
	}
	return nil
}

// DeliverWorkflowWakes hands up to limit due wakes to deliver, one at a time,
// while holding their row locks, so concurrent workers never deliver the same
// row at once. A wake deliver accepts is deleted; one it rejects is retried
// later with exponential backoff. It reports how many were delivered and
// whether the batch was full (more may be due). A crash mid-pass leaves the
// rows in place, and the next pass re-delivers them under the same idempotency
// key.
func (s *Store) DeliverWorkflowWakes(ctx context.Context, now time.Time, limit int, deliver func(context.Context, WorkflowWake) error) (int, bool, error) {
	var delivered, claimed int
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ClaimDueWorkflowWakes(ctx, sqlcgen.ClaimDueWorkflowWakesParams{Now: now, BatchLimit: int32(limit)})
		if err != nil {
			return fmt.Errorf("storage: claim due wakes: %w", err)
		}
		claimed = len(rows)
		for _, row := range rows {
			w := WorkflowWake{
				WorkflowID: row.WorkflowID, Topic: row.Topic, IdempotencyKey: row.IdempotencyKey,
				Payload: row.Payload, Attempts: int(row.Attempts),
			}
			derr := deliver(ctx, w)
			if errors.Is(derr, ErrWakeSkipped) {
				continue
			}
			if derr != nil {
				msg := derr.Error()
				if err := q.DeferWorkflowWake(ctx, sqlcgen.DeferWorkflowWakeParams{
					ID: row.ID, NextAttemptAt: now.Add(workflowWakeBackoff(w.Attempts)), LastError: &msg,
				}); err != nil {
					return fmt.Errorf("storage: defer wake %d: %w", row.ID, err)
				}
				continue
			}
			if err := q.DeleteWorkflowWake(ctx, row.ID); err != nil {
				return fmt.Errorf("storage: delete delivered wake %d: %w", row.ID, err)
			}
			delivered++
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return delivered, claimed == limit, nil
}

// Notify sends one NOTIFY on channel. It commits on its own, so notifications
// sent one after another from one goroutine arrive in that order.
func (s *Store) Notify(ctx context.Context, channel, payload string) error {
	if err := s.q.Notify(ctx, sqlcgen.NotifyParams{Channel: channel, Payload: payload}); err != nil {
		return fmt.Errorf("storage: notify %s: %w", channel, err)
	}
	return nil
}

// workflowWakeBackoff is 1s, 2s, 4s ... capped at maxWorkflowWakeBackoff.
func workflowWakeBackoff(attempts int) time.Duration {
	if attempts > 16 {
		return maxWorkflowWakeBackoff
	}
	return min(time.Second<<attempts, maxWorkflowWakeBackoff)
}
