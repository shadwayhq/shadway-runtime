package emailbind

import (
	"context"
	"fmt"
	"slices"

	"github.com/shadwayhq/shadway-runtime/providers/email"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// EnsureWebhookEndpoint reconciles the one Resend webhook endpoint the platform
// registers, so inbound deliveries reach this deployment. It is NOT a per-
// provision side effect: it runs at startup and on entitlement activation, and
// the reconcile is serialized through a Postgres row lock, so concurrent callers
// converge on exactly one endpoint at Resend.
//
// A deployment with no public base URL has no ingress; the call is then a no-op.
func (b *Binding) EnsureWebhookEndpoint(ctx context.Context) error {
	if b.webhookBase == "" {
		return nil
	}
	desiredURL := b.webhookBase + "/ingress/" + ProviderName

	_, err := b.store.ReconcileProviderWebhookEndpoint(ctx, ProviderName, account,
		func(current storage.ProviderWebhookEndpoint) (storage.WebhookEndpointUpdate, bool, error) {
			events := email.SubscribedEventTypes()
			// Already pointed where we want and fully sealed: only the event
			// set can be behind, when a release subscribes to a new event.
			if current.URL == desiredURL && len(current.ExternalRefCiphertext) > 0 && len(current.SecretCiphertext) > 0 {
				return storage.WebhookEndpointUpdate{}, false, b.ensureEvents(ctx, current, desiredURL, events)
			}

			// No endpoint id yet: create one and seal the id and minted secret.
			if len(current.ExternalRefCiphertext) == 0 {
				ep, err := b.provider.CreateIngress(ctx, desiredURL, events)
				if err != nil {
					return storage.WebhookEndpointUpdate{}, false, fmt.Errorf("emailbind: create webhook endpoint: %w", err)
				}
				return b.sealEndpoint(ep.ID, ep.SigningSecret)
			}

			// An endpoint exists but its URL drifted: update it in place, keeping
			// the existing signing secret (update does not re-mint it).
			id, err := b.cipher.OpenFor(secrets.ProviderWebhookPurpose(ProviderName, account, "external-ref"), current.ExternalRefCiphertext)
			if err != nil {
				return storage.WebhookEndpointUpdate{}, false, fmt.Errorf("emailbind: open webhook endpoint id: %w", err)
			}
			ep, err := b.provider.UpdateIngress(ctx, string(id), desiredURL, events)
			if err != nil {
				return storage.WebhookEndpointUpdate{}, false, fmt.Errorf("emailbind: update webhook endpoint: %w", err)
			}
			secret := ep.SigningSecret
			if secret == "" {
				// Update did not return a secret; keep the sealed one unchanged.
				return storage.WebhookEndpointUpdate{
					URL: desiredURL, ExternalRefCiphertext: current.ExternalRefCiphertext,
					SecretCiphertext: current.SecretCiphertext,
				}, true, nil
			}
			return b.sealEndpoint(ep.ID, secret)
		})
	return err
}

// ensureEvents subscribes the existing endpoint to any event it lacks. The
// update keeps the endpoint's id and signing secret, so the sealed row stands.
func (b *Binding) ensureEvents(ctx context.Context, current storage.ProviderWebhookEndpoint, url string, events []string) error {
	id, err := b.cipher.OpenFor(secrets.ProviderWebhookPurpose(ProviderName, account, "external-ref"), current.ExternalRefCiphertext)
	if err != nil {
		return fmt.Errorf("emailbind: open webhook endpoint id: %w", err)
	}
	eps, err := b.provider.ListIngress(ctx)
	if err != nil {
		return fmt.Errorf("emailbind: list webhook endpoints: %w", err)
	}
	for _, ep := range eps {
		if ep.ID != string(id) {
			continue
		}
		if !slices.ContainsFunc(events, func(e string) bool { return !slices.Contains(ep.Events, e) }) {
			return nil
		}
		if _, err := b.provider.UpdateIngress(ctx, ep.ID, url, events); err != nil {
			return fmt.Errorf("emailbind: subscribe webhook endpoint to new events: %w", err)
		}
		return nil
	}
	return nil
}

// WebhookSecret opens the sealed signing secret for the platform endpoint — the
// value the ingress edge verifies inbound deliveries with. ErrNotFound (from the
// store) means no endpoint has been provisioned yet.
func (b *Binding) WebhookSecret(ctx context.Context) (string, error) {
	return readSealedWebhookSecret(ctx, b.store, b.cipher)
}

// readSealedWebhookSecret opens the platform endpoint's sealed signing secret. It
// is the one reader, shared by the binding's WebhookSecret accessor and the
// provider's SecretSource, so the two never drift on purpose or scope.
func readSealedWebhookSecret(ctx context.Context, store *storage.Store, cipher *secrets.Cipher) (string, error) {
	ep, err := store.GetProviderWebhookEndpoint(ctx, ProviderName, account)
	if err != nil {
		return "", err
	}
	if len(ep.SecretCiphertext) == 0 {
		return "", storage.ErrNotFound
	}
	secret, err := cipher.OpenFor(secrets.ProviderWebhookPurpose(ProviderName, account, "secret"), ep.SecretCiphertext)
	if err != nil {
		return "", fmt.Errorf("emailbind: open webhook secret: %w", err)
	}
	return string(secret), nil
}

// sealEndpoint seals a Resend endpoint id and signing secret for persistence.
func (b *Binding) sealEndpoint(id, secret string) (storage.WebhookEndpointUpdate, bool, error) {
	sealedID, err := b.cipher.SealFor(secrets.ProviderWebhookPurpose(ProviderName, account, "external-ref"), []byte(id))
	if err != nil {
		return storage.WebhookEndpointUpdate{}, false, fmt.Errorf("emailbind: seal webhook endpoint id: %w", err)
	}
	sealedSecret, err := b.cipher.SealFor(secrets.ProviderWebhookPurpose(ProviderName, account, "secret"), []byte(secret))
	if err != nil {
		return storage.WebhookEndpointUpdate{}, false, fmt.Errorf("emailbind: seal webhook secret: %w", err)
	}
	base := b.webhookBase + "/ingress/" + ProviderName
	return storage.WebhookEndpointUpdate{
		URL: base, ExternalRefCiphertext: sealedID, SecretCiphertext: sealedSecret,
	}, true, nil
}
