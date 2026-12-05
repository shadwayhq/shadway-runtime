package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// jsonSanitizer is a leak guard that can remove protected values from a JSON
// record instead of refusing it.
type jsonSanitizer interface {
	SanitizeJSON(payload []byte) ([]byte, bool)
}

// IngressDelivery is one verified provider delivery waiting to be routed.
// Event is the translated event as JSON; the storage layer never interprets it.
type IngressDelivery struct {
	ID              int64
	Provider        string
	ProviderEventID string
	Event           []byte
	// Attempts is how many routes of this delivery already failed.
	Attempts int
}

// EnqueueIngressEvent holds a verified delivery for routing and, through the
// table's trigger, notifies workers at commit. A copy of a delivery still
// waiting is absorbed. The event passes the leak guard like every other
// durable sink.
func (s *Store) EnqueueIngressEvent(ctx context.Context, provider, providerEventID string, event []byte) error {
	// A provider's delivery is a record the system has to keep: refusing one
	// for a value in it lost the whole event, and a call whose end-of-call
	// webhook was refused never ended. A guard that can sanitize removes the
	// value and the delivery goes through; anything else is checked whole.
	if sz, ok := s.guard.(jsonSanitizer); ok {
		if clean, ok := sz.SanitizeJSON(event); ok {
			event = clean
		} else if err := s.checkDurable(ctx, "ingress_inbox", event); err != nil {
			return err
		}
	} else if err := s.checkDurable(ctx, "ingress_inbox", event); err != nil {
		return err
	}
	if err := s.q.EnqueueIngressEvent(ctx, sqlcgen.EnqueueIngressEventParams{
		Provider: provider, ProviderEventID: providerEventID, Event: event,
	}); err != nil {
		return fmt.Errorf("storage: enqueue ingress %s/%s: %w", provider, providerEventID, err)
	}
	return nil
}

// LeaseIngressEvents claims up to limit due deliveries under token until
// until. A delivery whose holder died is claimable again once its lease
// expires.
func (s *Store) LeaseIngressEvents(ctx context.Context, token string, until, now time.Time, limit int) ([]IngressDelivery, error) {
	rows, err := s.q.LeaseIngressEvents(ctx, sqlcgen.LeaseIngressEventsParams{
		LeaseToken: &token, LeaseUntil: &until, Now: now, BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: lease ingress events: %w", err)
	}
	out := make([]IngressDelivery, len(rows))
	for i, r := range rows {
		out[i] = IngressDelivery{
			ID: r.ID, Provider: r.Provider, ProviderEventID: r.ProviderEventID, Event: r.Event, Attempts: int(r.Attempts),
		}
	}
	return out, nil
}

// CompleteIngressEvent removes a routed delivery. A lost lease makes it a
// no-op: the holder that took over completes it.
func (s *Store) CompleteIngressEvent(ctx context.Context, id int64, token string) error {
	if err := s.q.DeleteIngressEvent(ctx, sqlcgen.DeleteIngressEventParams{ID: id, LeaseToken: &token}); err != nil {
		return fmt.Errorf("storage: complete ingress event %d: %w", id, err)
	}
	return nil
}

// RetryIngressEvent records a failed route and makes the delivery due again
// at next.
func (s *Store) RetryIngressEvent(ctx context.Context, id int64, token string, next time.Time, lastErr string) error {
	if err := s.q.RetryIngressEvent(ctx, sqlcgen.RetryIngressEventParams{
		ID: id, LeaseToken: &token, NextAttemptAt: next, LastError: &lastErr,
	}); err != nil {
		return fmt.Errorf("storage: retry ingress event %d: %w", id, err)
	}
	return nil
}

// PostponeIngressEvent makes the delivery due again at next without counting
// a failure.
func (s *Store) PostponeIngressEvent(ctx context.Context, id int64, token string, next time.Time) error {
	if err := s.q.PostponeIngressEvent(ctx, sqlcgen.PostponeIngressEventParams{
		ID: id, LeaseToken: &token, NextAttemptAt: next,
	}); err != nil {
		return fmt.Errorf("storage: postpone ingress event %d: %w", id, err)
	}
	return nil
}

// ReleaseHeldIngressEvent hands a leased delivery back untouched: its schedule
// and attempts are unchanged, and any drainer may take it at once.
func (s *Store) ReleaseHeldIngressEvent(ctx context.Context, id int64, token string) error {
	if err := s.q.ReleaseHeldIngressEvent(ctx, sqlcgen.ReleaseHeldIngressEventParams{ID: id, LeaseToken: &token}); err != nil {
		return fmt.Errorf("storage: release ingress event %d: %w", id, err)
	}
	return nil
}
