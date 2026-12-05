package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WebhookDelivery is one leased event delivery. SecretCiphertext remains sealed
// until the dispatcher is ready to sign the exact body.
type WebhookDelivery struct {
	ID                   string
	EndpointID           string
	URL                  string
	SecretCiphertext     []byte
	PrevSecretCiphertext []byte
	PrevSecretExpiresAt  *time.Time
	AttemptCount         int
	Event                Event
}

// ClaimWebhookDelivery leases one due delivery. The lease token fences every
// completion, so a stalled dispatcher cannot overwrite a later attempt.
func (s *Store) ClaimWebhookDelivery(ctx context.Context, token string, now, leaseUntil time.Time) (WebhookDelivery, error) {
	var d WebhookDelivery
	err := s.pool.QueryRow(ctx, `with candidate as (
		select d.id from webhook_deliveries d
		join webhook_endpoints w on w.id = d.endpoint_id
		where w.status = 'enabled'
		  and d.next_attempt_at <= $1
		  and d.status in ('pending', 'failed')
		  and (d.lease_expires_at is null or d.lease_expires_at < $1)
		order by d.next_attempt_at, d.created_at
		limit 1 for update of d skip locked
	), claimed as (
		update webhook_deliveries d
		set status = 'pending', attempt = attempt + 1,
		    lease_token = $2, lease_expires_at = $3, updated_at = $1
		from candidate where d.id = candidate.id
		returning d.id, d.endpoint_id, d.event_id, d.attempt
	)
	select c.id, c.endpoint_id, w.url, w.secret_ciphertext,
	       w.prev_secret_ciphertext, w.prev_secret_expires_at, c.attempt,
	       e.id, e.org_id, e.mode, e.mandate_id, e.sequence, e.type, e.data, e.occurred_at
	from claimed c join webhook_endpoints w on w.id = c.endpoint_id
	join events e on e.id = c.event_id`, now, token, leaseUntil).Scan(
		&d.ID, &d.EndpointID, &d.URL, &d.SecretCiphertext,
		&d.PrevSecretCiphertext, &d.PrevSecretExpiresAt, &d.AttemptCount,
		&d.Event.ID, &d.Event.OrgID, &d.Event.Mode, &d.Event.MandateID, &d.Event.Sequence,
		&d.Event.Type, &d.Event.Data, &d.Event.OccurredAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return WebhookDelivery{}, ErrNotFound
	}
	if err != nil {
		return WebhookDelivery{}, fmt.Errorf("storage: claim webhook delivery: %w", err)
	}
	return d, nil
}

func (s *Store) CompleteWebhookDelivery(ctx context.Context, id, endpointID, token string, status int, at time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `update webhook_deliveries
		set status = 'succeeded', last_response_status = $4, delivered_at = $5,
		    lease_token = null, lease_expires_at = null, last_error = null, updated_at = $5
		where id = $1 and endpoint_id = $2 and lease_token = $3 and status = 'pending'`, id, endpointID, token, status, at)
	if err != nil {
		return fmt.Errorf("storage: complete webhook delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `update webhook_endpoints
		set consecutive_failures = 0, updated_at = $2 where id = $1`, endpointID, at); err != nil {
		return fmt.Errorf("storage: reset webhook endpoint failures: %w", err)
	}
	return tx.Commit(ctx)
}

// FailWebhookDelivery releases a fenced lease for retry and advances endpoint
// health. Repeated failures disable the endpoint so a broken destination cannot
// consume resources forever; re-enabling it through the API resumes pending rows.
func (s *Store) FailWebhookDelivery(ctx context.Context, id, endpointID, token string, status *int, detail string, next, at time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `update webhook_deliveries
		set status = 'failed', last_response_status = $4, last_error = $5,
		    next_attempt_at = $6, lease_token = null, lease_expires_at = null, updated_at = $7
		where id = $1 and endpoint_id = $2 and lease_token = $3 and status = 'pending'`,
		id, endpointID, token, status, detail, next, at)
	if err != nil {
		return fmt.Errorf("storage: fail webhook delivery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx, `update webhook_endpoints
		set consecutive_failures = consecutive_failures + 1,
		    status = case when consecutive_failures + 1 >= 12 then 'disabled' else status end,
		    disabled_at = case when consecutive_failures + 1 >= 12 then $2 else disabled_at end,
		    updated_at = $2 where id = $1`, endpointID, at); err != nil {
		return fmt.Errorf("storage: advance webhook endpoint failures: %w", err)
	}
	return tx.Commit(ctx)
}
