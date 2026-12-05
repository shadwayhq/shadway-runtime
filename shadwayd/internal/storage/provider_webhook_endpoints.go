package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ProviderWebhookEndpoint is the one webhook endpoint Shadway registers per
// provider account. The provider-side id and signing secret are ciphertext; the
// caller that owns the cipher opens them.
type ProviderWebhookEndpoint struct {
	Provider              string
	Account               string
	URL                   string
	ExternalRefCiphertext []byte
	SecretCiphertext      []byte
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// WebhookEndpointUpdate is what a reconcile decides to persist onto the endpoint
// row. Empty ciphertexts clear the columns.
type WebhookEndpointUpdate struct {
	URL                   string
	ExternalRefCiphertext []byte
	SecretCiphertext      []byte
}

// GetProviderWebhookEndpoint reads the singleton endpoint row. ErrNotFound when
// no reconcile has materialized it yet.
func (s *Store) GetProviderWebhookEndpoint(ctx context.Context, provider, account string) (ProviderWebhookEndpoint, error) {
	row, err := s.q.GetProviderWebhookEndpoint(ctx, sqlcgen.GetProviderWebhookEndpointParams{
		Provider: provider, Account: account,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ProviderWebhookEndpoint{}, ErrNotFound
	}
	if err != nil {
		return ProviderWebhookEndpoint{}, fmt.Errorf("storage: get provider webhook endpoint %s/%s: %w", provider, account, err)
	}
	return providerWebhookEndpointFromRow(row), nil
}

// ReconcileProviderWebhookEndpoint materializes the singleton row, locks it, and
// runs decide against the current row inside one transaction. The row lock
// serializes concurrent callers, so exactly one reconcile touches the provider at
// a time — the guarantee the webhook singleton depends on. When decide reports
// persist, the returned update is written; otherwise the current row is returned
// unchanged. decide may call the provider (create/update the endpoint) and seal
// the secret it gets back before returning.
func (s *Store) ReconcileProviderWebhookEndpoint(ctx context.Context, provider, account string, decide func(current ProviderWebhookEndpoint) (WebhookEndpointUpdate, bool, error)) (ProviderWebhookEndpoint, error) {
	var out ProviderWebhookEndpoint
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.EnsureProviderWebhookEndpoint(ctx, sqlcgen.EnsureProviderWebhookEndpointParams{
			Provider: provider, Account: account,
		}); err != nil {
			return fmt.Errorf("storage: ensure provider webhook endpoint %s/%s: %w", provider, account, err)
		}
		locked, err := q.GetProviderWebhookEndpointForUpdate(ctx, sqlcgen.GetProviderWebhookEndpointForUpdateParams{
			Provider: provider, Account: account,
		})
		if err != nil {
			return fmt.Errorf("storage: lock provider webhook endpoint %s/%s: %w", provider, account, err)
		}
		current := providerWebhookEndpointFromRow(locked)
		update, persist, err := decide(current)
		if err != nil {
			return err
		}
		if !persist {
			out = current
			return nil
		}
		written, err := q.UpdateProviderWebhookEndpoint(ctx, sqlcgen.UpdateProviderWebhookEndpointParams{
			Provider: provider, Account: account, Url: update.URL,
			ExternalRefCiphertext: update.ExternalRefCiphertext,
			SecretCiphertext:      update.SecretCiphertext,
		})
		if err != nil {
			return fmt.Errorf("storage: update provider webhook endpoint %s/%s: %w", provider, account, err)
		}
		out = providerWebhookEndpointFromRow(written)
		return nil
	})
	if err != nil {
		return ProviderWebhookEndpoint{}, err
	}
	return out, nil
}

func providerWebhookEndpointFromRow(r sqlcgen.ProviderWebhookEndpoint) ProviderWebhookEndpoint {
	return ProviderWebhookEndpoint{
		Provider: r.Provider, Account: r.Account, URL: r.Url,
		ExternalRefCiphertext: r.ExternalRefCiphertext,
		SecretCiphertext:      r.SecretCiphertext,
		CreatedAt:             r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}
