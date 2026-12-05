// Package service holds the use-cases behind the API: the business steps for a
// request, sitting between the HTTP handlers (which only translate to and from
// the wire) and storage (which only persists). A handler calls one method here
// and maps the result; the rules — how a secret is minted, when a mode is
// allowed, how a page is assembled — live here, once, independent of HTTP.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrLiveModeRequired is returned when a test-mode caller tries to mint a
// live-mode key. A test credential must never be able to create a live one; that
// would be an escalation from the sandbox into production.
var ErrLiveModeRequired = errors.New("service: creating a live-mode key requires a live-mode key")

// ErrUnsupportedAPIVersion is returned when an organization tries to select a
// contract version this server does not implement.
var ErrUnsupportedAPIVersion = errors.New("service: unsupported API version")

const CurrentAPIVersion = "2026-08-12"

// ErrInvalidCursor is returned when a pagination cursor was not one we issued.
var ErrInvalidCursor = errors.New("service: invalid pagination cursor")

// Identity is the use-cases behind the organization and API-key endpoints. Every
// method is scoped to one organization; the caller passes the principal's org id
// and, where mode matters, the principal's mode.
type Identity struct {
	store *storage.Store
}

// NewIdentity builds the identity use-cases over a store.
func NewIdentity(store *storage.Store) *Identity { return &Identity{store: store} }

// Organization reads the calling organization.
func (s *Identity) Organization(ctx context.Context, orgID string) (storage.Organization, error) {
	return s.store.GetOrganization(ctx, orgID)
}

// OrgUpdate is the set of organization fields a caller may change. A nil field
// is left untouched, so an update changes only what the caller sent.
type OrgUpdate struct {
	Name              *string
	DefaultAPIVersion *string
	Metadata          map[string]string
}

// UpdateOrganization applies a partial update and returns the result.
func (s *Identity) UpdateOrganization(ctx context.Context, callerMode, orgID string, u OrgUpdate) (storage.Organization, error) {
	if callerMode != "live" {
		return storage.Organization{}, ErrLiveModeRequired
	}
	if u.DefaultAPIVersion != nil && *u.DefaultAPIVersion != CurrentAPIVersion {
		return storage.Organization{}, ErrUnsupportedAPIVersion
	}
	patch := storage.OrganizationPatch{Name: u.Name, DefaultAPIVersion: u.DefaultAPIVersion}
	if u.Metadata != nil {
		raw, err := marshalMetadata(u.Metadata)
		if err != nil {
			return storage.Organization{}, err
		}
		patch.Metadata = raw
	}
	return s.store.UpdateOrganization(ctx, orgID, patch)
}

// NewKey is a request to mint an API key. Livemode is optional: absent, the new
// key takes the caller's own mode.
type NewKey struct {
	Name     string
	Livemode *bool
	Metadata map[string]string
}

// CreatedKey is a freshly minted key together with its one-time secret. The
// secret is returned exactly once, here, and never again.
type CreatedKey struct {
	Key    storage.ApiKey
	Secret string
}

// CreateApiKey mints a key for the organization. A live caller may create keys
// in either mode; a test caller may create only test keys — asking for a live
// key from test mode is refused. The secret is generated here, hashed for
// storage, and returned once in the clear.
func (s *Identity) CreateApiKey(ctx context.Context, callerMode, orgID string, n NewKey) (CreatedKey, error) {
	live := callerMode == "live"
	if n.Livemode != nil {
		live = *n.Livemode
	}
	if live && callerMode != "live" {
		return CreatedKey{}, ErrLiveModeRequired
	}
	mode := "test"
	if live {
		mode = "live"
	}

	secret, err := secrets.Generate(mode)
	if err != nil {
		return CreatedKey{}, err
	}
	raw, err := marshalMetadata(n.Metadata)
	if err != nil {
		return CreatedKey{}, err
	}
	key, err := s.store.CreateApiKey(ctx, storage.NewApiKey{
		ID: ids.New("ak"), OrgID: orgID, Name: n.Name, Mode: mode,
		SecretHash: secret.Hash, Last4: secret.Last4, Metadata: raw,
	})
	if err != nil {
		return CreatedKey{}, err
	}
	return CreatedKey{Key: key, Secret: secret.Token}, nil
}

// ApiKeyPage is one page of keys plus whether more follow and the cursor to
// resume from.
type ApiKeyPage struct {
	Keys       []storage.ApiKey
	HasMore    bool
	NextCursor string
}

// ListApiKeys returns a page of keys newest first. It asks storage for one more
// than the page size: if the extra row comes back, there is another page, and
// the cursor to resume from is the last row of this page.
func (s *Identity) ListApiKeys(ctx context.Context, callerMode, orgID string, limit int, after string) (ApiKeyPage, error) {
	var afterCreated *time.Time
	var afterID *string
	if after != "" {
		t, id, err := cursor.Decode(after)
		if err != nil {
			return ApiKeyPage{}, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
		}
		afterCreated, afterID = &t, &id
	}

	rows, err := s.store.ListApiKeys(ctx, orgID, callerMode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return ApiKeyPage{}, err
	}

	page := ApiKeyPage{Keys: rows}
	if len(rows) > limit {
		page.HasMore = true
		page.Keys = rows[:limit]
		last := page.Keys[len(page.Keys)-1]
		page.NextCursor = cursor.Encode(last.CreatedAt, last.ID)
	}
	return page, nil
}

// RevokeApiKey turns a key off. Repeating the operation returns the unchanged
// revoked key, so callers can safely retry after losing the first response. A key
// is never deleted and its original revocation timestamp remains in the audit trail.
func (s *Identity) RevokeApiKey(ctx context.Context, callerMode, orgID, keyID, reason string) (storage.ApiKey, error) {
	// reason will be attached to the audit record once the audit ledger covers
	// identity actions; the revoke itself is already durable.
	_ = reason
	return s.store.RevokeApiKey(ctx, keyID, orgID, callerMode)
}

// marshalMetadata encodes developer metadata to the JSON we store. A nil map is
// stored as an empty object, so the column is never null and reads back as {}.
func marshalMetadata(m map[string]string) ([]byte, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("service: encode metadata: %w", err)
	}
	return raw, nil
}
