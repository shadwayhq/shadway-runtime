package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// The Store backs the SDK ingress ports directly, the same way it backs the
// ledger and agent ports. These assertions fail here, not at wiring time, if a
// port's shape drifts.
var (
	_ ingress.Dedupe   = (*Store)(nil)
	_ ingress.Recorder = (*Store)(nil)
)

// ingressLeaseWindow bounds how long one delivery may hold an event's processing
// lease before a redelivery may reclaim it. It caps the stall a process death
// between Claim and Complete can cause; the router completes well within it.
const ingressLeaseWindow = 60 * time.Second

// Claim acquires the processing lease for one provider event. A fresh, released,
// or expired lease is (re)claimed under a new fencing token; a live lease held by
// another delivery returns ClaimBusy; a completed event returns ClaimCompleted
// forever. The decision is a single conditional upsert, so competing deliveries
// cannot both acquire — database time and the WHERE clause settle the race.
func (s *Store) Claim(ctx context.Context, provider, eventID string) (ingress.Claim, error) {
	token := ids.New("lease")
	row, err := s.q.ClaimIngressEvent(ctx, sqlcgen.ClaimIngressEventParams{
		Provider: provider, ProviderEventID: eventID,
		Token: token, LeaseExpires: time.Now().Add(ingressLeaseWindow),
	})
	if err == nil {
		// The upsert returned our row: we own a fresh lease.
		return ingress.Claim{State: ingress.ClaimAcquired, Token: derefStr(row.LeaseToken)}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ingress.Claim{}, fmt.Errorf("storage: claim ingress %s/%s: %w", provider, eventID, err)
	}

	// The conditional upsert changed nothing: the event is completed or its lease
	// is live and held by someone else. Read the row to tell which.
	cur, err := s.q.GetIngressEvent(ctx, sqlcgen.GetIngressEventParams{Provider: provider, ProviderEventID: eventID})
	if err != nil {
		return ingress.Claim{}, fmt.Errorf("storage: read ingress %s/%s: %w", provider, eventID, err)
	}
	if cur.CompletedAt != nil {
		return ingress.Claim{State: ingress.ClaimCompleted}, nil
	}
	return ingress.Claim{State: ingress.ClaimBusy}, nil
}

// Complete marks the event processed, but only while token still owns the lease,
// so a resurrected slow worker cannot complete an event another delivery took
// over. A stale token matches no row and is a silent no-op, per the port
// contract.
func (s *Store) Complete(ctx context.Context, provider, eventID, token string) error {
	if err := s.q.CompleteIngressEvent(ctx, sqlcgen.CompleteIngressEventParams{
		Provider: provider, ProviderEventID: eventID, LeaseToken: strPtr(token),
	}); err != nil {
		return fmt.Errorf("storage: complete ingress %s/%s: %w", provider, eventID, err)
	}
	return nil
}

// Release drops the caller's lease on a failure so a retry reclaims immediately.
// Token-guarded like Complete.
func (s *Store) Release(ctx context.Context, provider, eventID, token string) error {
	if err := s.q.ReleaseIngressEvent(ctx, sqlcgen.ReleaseIngressEventParams{
		Provider: provider, ProviderEventID: eventID, LeaseToken: strPtr(token),
	}); err != nil {
		return fmt.Errorf("storage: release ingress %s/%s: %w", provider, eventID, err)
	}
	return nil
}

// Record persists one normalized inbound event, idempotent on (provider, event
// id): a retried route after a lost acknowledgement inserts nothing and keeps the
// first payload. The SDK [ingress.Recorder] port carries no tenant, so org and
// mode are recorded NULL here — correct for a true orphan. The ingress edge
// resolves the tenant of a routed event through its Correlator and records the
// scoped row via [Store.RecordScopedEvent]; this port is the orphan path.
func (s *Store) Record(ctx context.Context, ev shadway.ExternalEvent) error {
	return s.recordExternalEvent(ctx, "", "", ev)
}

// RecordScopedEvent persists a routed event with the tenant its correlation
// resolved to, and appends the external_event.received public event in the SAME
// transaction, so the stored occurrence and the event announcing it are never out
// of step. The caller supplies the already-shaped received event (it owns the
// contract payload and the mandate the event belongs to); this method fills the
// insert-once external_events row and keys both writes on the same delivery, so a
// redelivery is an idempotent no-op on both.
func (s *Store) RecordScopedEvent(ctx context.Context, orgID, mode string, ev shadway.ExternalEvent, received outbox.Event) error {
	raw, err := marshalEventPayload(ev)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.RecordExternalEvent(ctx, sqlcgen.RecordExternalEventParams{
			ID: ids.New("ext"), OrgID: strPtr(orgID), Mode: strPtr(mode),
			Provider: ev.Provider, ProviderEventID: ev.ProviderEventID,
			Capability: ev.Capability, Kind: ev.Kind, TaskID: strPtr(ev.TaskID),
			CorrelationKey: ev.CorrelationKey, Payload: raw, Proof: ev.Proof, ReceivedAt: ev.ReceivedAt,
		}); err != nil {
			return fmt.Errorf("storage: record external event %s/%s: %w", ev.Provider, ev.ProviderEventID, err)
		}
		if _, err := appendEvent(ctx, q, received); err != nil {
			return fmt.Errorf("storage: append external event received %s/%s: %w", ev.Provider, ev.ProviderEventID, err)
		}
		return nil
	})
}

func (s *Store) recordExternalEvent(ctx context.Context, orgID, mode string, ev shadway.ExternalEvent) error {
	raw, err := marshalEventPayload(ev)
	if err != nil {
		return err
	}
	if err := s.q.RecordExternalEvent(ctx, sqlcgen.RecordExternalEventParams{
		ID: ids.New("ext"), OrgID: strPtr(orgID), Mode: strPtr(mode),
		Provider: ev.Provider, ProviderEventID: ev.ProviderEventID,
		Capability: ev.Capability, Kind: ev.Kind, TaskID: strPtr(ev.TaskID),
		CorrelationKey: ev.CorrelationKey, Payload: raw, Proof: ev.Proof, ReceivedAt: ev.ReceivedAt,
	}); err != nil {
		return fmt.Errorf("storage: record external event %s/%s: %w", ev.Provider, ev.ProviderEventID, err)
	}
	return nil
}

// marshalEventPayload renders an event's provider-normalized payload as JSON,
// defaulting a nil payload to an empty object so the jsonb column is never NULL.
func marshalEventPayload(ev shadway.ExternalEvent) ([]byte, error) {
	payload := ev.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("storage: marshal external event payload: %w", err)
	}
	return raw, nil
}

// LookupCorrelation resolves one capability correlation key to the task that owns
// it within a tenant scope, or ErrNotFound when no task claims it.
func (s *Store) LookupCorrelation(ctx context.Context, orgID, mode, capability, key string) (string, error) {
	taskID, err := s.q.LookupCorrelation(ctx, sqlcgen.LookupCorrelationParams{
		OrgID: orgID, Mode: mode, Capability: capability, CorrelationKey: key,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: lookup correlation %s/%s: %w", capability, key, err)
	}
	return taskID, nil
}

// PutCorrelation records the link from a correlation key to a task when the task
// begins an outbound interaction. Insert-once: a replayed send never disturbs an
// existing correlation.
func (s *Store) PutCorrelation(ctx context.Context, orgID, mode, capability, key, taskID string) error {
	if err := s.q.PutCorrelation(ctx, sqlcgen.PutCorrelationParams{
		OrgID: orgID, Mode: mode, Capability: capability, CorrelationKey: key, TaskID: taskID,
	}); err != nil {
		return fmt.Errorf("storage: put correlation %s/%s: %w", capability, key, err)
	}
	return nil
}

// nilStr is strPtr's twin for a tenant field that may be legitimately absent: an
// empty org or mode on an orphan event stores as NULL, which the schema now
// permits, rather than as a value masquerading as a tenant.
func nilStr(s string) *string { return strPtr(s) }
