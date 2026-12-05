package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// rotationGrace is how long a rotated-out signing secret stays valid, so
// signatures in flight still verify while a receiver rolls over to the new one.
const rotationGrace = 24 * time.Hour

// Webhooks is the use-cases behind the webhook-endpoint endpoints. It owns the
// signing secret's lifecycle: minting it, encrypting it for storage, and
// returning the clear value exactly once. The clock feeds the rotation grace
// deadline so time is injected, never read directly.
type Webhooks struct {
	store  *storage.Store
	cipher *secrets.Cipher
	clock  shadway.Clock
}

// NewWebhooks builds the webhook use-cases over a store, a cipher for the
// signing secret at rest, and a clock.
func NewWebhooks(store *storage.Store, cipher *secrets.Cipher, clock shadway.Clock) *Webhooks {
	return &Webhooks{store: store, cipher: cipher, clock: clock}
}

// NewWebhookEndpoint is a request to create an endpoint.
type NewWebhookEndpoint struct {
	URL              string
	SubscribedEvents []string
	Metadata         map[string]string
}

// CreatedWebhookEndpoint is a freshly created endpoint together with its signing
// secret. The secret is returned exactly once, here.
type CreatedWebhookEndpoint struct {
	Endpoint storage.WebhookEndpoint
	Secret   string
}

// CreateWebhookEndpoint mints a signing secret, stores its ciphertext with the
// endpoint, and returns the endpoint plus the one-time secret.
func (s *Webhooks) CreateWebhookEndpoint(ctx context.Context, orgID, mode string, n NewWebhookEndpoint) (CreatedWebhookEndpoint, error) {
	secret, err := secrets.GenerateWebhookSecret()
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	ciphertext, err := s.cipher.Seal([]byte(secret.Token))
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	meta, err := marshalMetadata(n.Metadata)
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	endpoint, err := s.store.CreateWebhookEndpoint(ctx, storage.NewWebhookEndpoint{
		OrgID: orgID, Mode: mode, URL: n.URL, SubscribedEvents: n.SubscribedEvents,
		SecretCiphertext: ciphertext, Metadata: meta,
	})
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	return CreatedWebhookEndpoint{Endpoint: endpoint, Secret: secret.Token}, nil
}

// WebhookEndpoint reads one endpoint within the caller's organization and mode.
func (s *Webhooks) WebhookEndpoint(ctx context.Context, orgID, mode, id string) (storage.WebhookEndpoint, error) {
	return s.store.GetWebhookEndpoint(ctx, id, orgID, mode)
}

// WebhookEndpointUpdate is the set of endpoint fields a caller may change. A nil
// field is left untouched.
type WebhookEndpointUpdate struct {
	URL              *string
	SubscribedEvents *[]string
	Status           *string
	Metadata         map[string]string
}

// UpdateWebhookEndpoint applies a partial update and returns the endpoint.
func (s *Webhooks) UpdateWebhookEndpoint(ctx context.Context, orgID, mode, id string, u WebhookEndpointUpdate) (storage.WebhookEndpoint, error) {
	patch := storage.WebhookEndpointPatch{URL: u.URL, SubscribedEvents: u.SubscribedEvents, Status: u.Status}
	if u.Metadata != nil {
		raw, err := marshalMetadata(u.Metadata)
		if err != nil {
			return storage.WebhookEndpoint{}, err
		}
		patch.Metadata = raw
	}
	return s.store.UpdateWebhookEndpoint(ctx, id, orgID, mode, patch)
}

// DeleteWebhookEndpoint permanently removes an endpoint.
func (s *Webhooks) DeleteWebhookEndpoint(ctx context.Context, orgID, mode, id string) error {
	return s.store.DeleteWebhookEndpoint(ctx, id, orgID, mode)
}

// RotateWebhookEndpointSecret mints a new signing secret, keeps the previous one
// valid for the grace window, and returns the endpoint plus the new secret once.
func (s *Webhooks) RotateWebhookEndpointSecret(ctx context.Context, orgID, mode, id string) (CreatedWebhookEndpoint, error) {
	secret, err := secrets.GenerateWebhookSecret()
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	ciphertext, err := s.cipher.Seal([]byte(secret.Token))
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	endpoint, err := s.store.RotateWebhookEndpointSecret(ctx, id, orgID, mode, ciphertext, s.clock.Now().Add(rotationGrace))
	if err != nil {
		return CreatedWebhookEndpoint{}, err
	}
	return CreatedWebhookEndpoint{Endpoint: endpoint, Secret: secret.Token}, nil
}

// WebhookEndpointPage is one page of endpoints plus whether more follow and the
// resume cursor.
type WebhookEndpointPage struct {
	Endpoints  []storage.WebhookEndpoint
	HasMore    bool
	NextCursor string
}

// ListWebhookEndpoints returns a page of endpoints newest first.
func (s *Webhooks) ListWebhookEndpoints(ctx context.Context, orgID, mode string, limit int, after string) (WebhookEndpointPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return WebhookEndpointPage{}, err
	}
	rows, err := s.store.ListWebhookEndpoints(ctx, orgID, mode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return WebhookEndpointPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e storage.WebhookEndpoint) (time.Time, string) {
		return e.CreatedAt, e.ID
	})
	return WebhookEndpointPage{Endpoints: page, HasMore: hasMore, NextCursor: next}, nil
}
