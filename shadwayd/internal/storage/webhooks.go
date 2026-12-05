package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// WebhookEndpoint is a destination that receives signed events. The signing
// secret is held only as ciphertext; this struct never carries it in the clear,
// and the API returns it just once, at creation and rotation.
type WebhookEndpoint struct {
	ID               string
	OrgID            string
	Mode             string
	URL              string
	SubscribedEvents []string
	Status           string
	Metadata         []byte
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// NewWebhookEndpoint holds the fields to create an endpoint, including the
// already-encrypted signing secret.
type NewWebhookEndpoint struct {
	OrgID            string
	Mode             string
	URL              string
	SubscribedEvents []string
	SecretCiphertext []byte
	Metadata         []byte
}

// CreateWebhookEndpoint stores a new endpoint and returns it.
func (s *Store) CreateWebhookEndpoint(ctx context.Context, n NewWebhookEndpoint) (WebhookEndpoint, error) {
	row, err := s.q.InsertWebhookEndpoint(ctx, sqlcgen.InsertWebhookEndpointParams{
		ID: ids.New("whe"), OrgID: n.OrgID, Mode: n.Mode, Url: n.URL,
		SubscribedEvents: n.SubscribedEvents, SecretCiphertext: n.SecretCiphertext, Metadata: n.Metadata,
	})
	if err != nil {
		return WebhookEndpoint{}, fmt.Errorf("storage: create webhook endpoint: %w", err)
	}
	return webhookFromRow(row), nil
}

// GetWebhookEndpoint reads one endpoint within an organization and mode.
func (s *Store) GetWebhookEndpoint(ctx context.Context, id, orgID, mode string) (WebhookEndpoint, error) {
	row, err := s.q.GetWebhookEndpoint(ctx, sqlcgen.GetWebhookEndpointParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return WebhookEndpoint{}, ErrNotFound
	}
	if err != nil {
		return WebhookEndpoint{}, fmt.Errorf("storage: get webhook endpoint %s: %w", id, err)
	}
	return webhookFromRow(row), nil
}

// WebhookEndpointPatch is the set of endpoint fields a caller may change. A nil
// field is left untouched.
type WebhookEndpointPatch struct {
	URL              *string
	SubscribedEvents *[]string
	Status           *string
	Metadata         []byte
}

// UpdateWebhookEndpoint applies a patch and returns the updated endpoint, under
// a row lock so a partial update coalesces against a consistent current row.
func (s *Store) UpdateWebhookEndpoint(ctx context.Context, id, orgID, mode string, patch WebhookEndpointPatch) (WebhookEndpoint, error) {
	var out sqlcgen.WebhookEndpoint
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetWebhookEndpointForUpdate(ctx, sqlcgen.GetWebhookEndpointForUpdateParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock webhook endpoint %s: %w", id, err)
		}

		url := coalesce(patch.URL, cur.Url)
		events := cur.SubscribedEvents
		if patch.SubscribedEvents != nil {
			events = *patch.SubscribedEvents
		}
		status := coalesce(patch.Status, cur.Status)
		metadata := cur.Metadata
		if patch.Metadata != nil {
			metadata = patch.Metadata
		}

		out, err = q.UpdateWebhookEndpoint(ctx, sqlcgen.UpdateWebhookEndpointParams{
			ID: id, OrgID: orgID, Mode: mode, Url: url, SubscribedEvents: events, Status: status, Metadata: metadata,
		})
		if err != nil {
			return fmt.Errorf("storage: update webhook endpoint %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return webhookFromRow(out), nil
}

// RotateWebhookEndpointSecret installs newCiphertext as the endpoint's secret,
// keeping the previous one valid until prevExpiresAt, and returns the endpoint.
func (s *Store) RotateWebhookEndpointSecret(ctx context.Context, id, orgID, mode string, newCiphertext []byte, prevExpiresAt time.Time) (WebhookEndpoint, error) {
	row, err := s.q.RotateWebhookEndpointSecret(ctx, sqlcgen.RotateWebhookEndpointSecretParams{
		ID: id, OrgID: orgID, Mode: mode, SecretCiphertext: newCiphertext, PrevSecretExpiresAt: &prevExpiresAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return WebhookEndpoint{}, ErrNotFound
	}
	if err != nil {
		return WebhookEndpoint{}, fmt.Errorf("storage: rotate webhook endpoint secret %s: %w", id, err)
	}
	return webhookFromRow(row), nil
}

// DeleteWebhookEndpoint permanently removes the endpoint and its pending
// deliveries. It returns ErrNotFound when nothing matched.
func (s *Store) DeleteWebhookEndpoint(ctx context.Context, id, orgID, mode string) error {
	_, err := s.q.DeleteWebhookEndpoint(ctx, sqlcgen.DeleteWebhookEndpointParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: delete webhook endpoint %s: %w", id, err)
	}
	return nil
}

// ListWebhookEndpoints returns up to limit endpoints for an org and mode, newest
// first, resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListWebhookEndpoints(ctx context.Context, orgID, mode string, limit int32, afterCreated *time.Time, afterID *string) ([]WebhookEndpoint, error) {
	rows, err := s.q.ListWebhookEndpoints(ctx, sqlcgen.ListWebhookEndpointsParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list webhook endpoints for %s/%s: %w", orgID, mode, err)
	}
	endpoints := make([]WebhookEndpoint, len(rows))
	for i, row := range rows {
		endpoints[i] = webhookFromRow(row)
	}
	return endpoints, nil
}

func webhookFromRow(row sqlcgen.WebhookEndpoint) WebhookEndpoint {
	return WebhookEndpoint{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, URL: row.Url,
		SubscribedEvents: row.SubscribedEvents, Status: row.Status, Metadata: row.Metadata,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
