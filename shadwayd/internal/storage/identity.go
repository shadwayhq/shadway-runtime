package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrNotFound is returned when a looked-up row does not exist, so callers can
// map it to a 404 without depending on the driver's sentinel.
var ErrNotFound = errors.New("storage: not found")

// ErrAlreadyExists is returned when a create names an id that is already
// taken. Callers that reserve ids up front read it as "an earlier attempt got
// there first" and fetch what that attempt created.
var ErrAlreadyExists = errors.New("storage: already exists")

// Organization is the tenant record. An organization has no mode: it owns live
// and test data alike.
type Organization struct {
	ID                string
	Name              string
	DefaultAPIVersion string
	Metadata          []byte
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// CreateOrganization inserts a new organization.
func (s *Store) CreateOrganization(ctx context.Context, id, name, defaultAPIVersion string, metadata []byte) error {
	if err := s.q.InsertOrganization(ctx, sqlcgen.InsertOrganizationParams{
		ID:                id,
		Name:              name,
		DefaultApiVersion: defaultAPIVersion,
		Metadata:          metadata,
	}); err != nil {
		return fmt.Errorf("storage: create organization %s: %w", id, err)
	}
	return nil
}

// GetOrganization reads one organization.
func (s *Store) GetOrganization(ctx context.Context, id string) (Organization, error) {
	row, err := s.q.GetOrganization(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("storage: get organization %s: %w", id, err)
	}
	return orgFromRow(row), nil
}

// OrganizationPatch is the set of organization fields a caller may change. A nil
// field is left as it is; only the fields present in the request are touched.
type OrganizationPatch struct {
	Name              *string
	DefaultAPIVersion *string
	Metadata          []byte
}

// UpdateOrganization applies a patch and returns the updated organization. Each
// nil field coalesces to the stored value, so a partial update changes only what
// the caller sent.
func (s *Store) UpdateOrganization(ctx context.Context, id string, patch OrganizationPatch) (Organization, error) {
	row, err := s.q.UpdateOrganization(ctx, sqlcgen.UpdateOrganizationParams{
		ID: id, Name: patch.Name, DefaultApiVersion: patch.DefaultAPIVersion, Metadata: patch.Metadata,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("storage: update organization %s: %w", id, err)
	}
	return orgFromRow(row), nil
}

func orgFromRow(row sqlcgen.Organization) Organization {
	return Organization{
		ID: row.ID, Name: row.Name, DefaultAPIVersion: row.DefaultApiVersion,
		Metadata: row.Metadata, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// ApiKey is a credential record, without its secret.
type ApiKey struct {
	ID         string
	OrgID      string
	Name       string
	Mode       string
	Last4      string
	Status     string
	Metadata   []byte
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

// NewApiKey holds the fields needed to store a freshly minted key. secretHash is
// the SHA-256 of the full secret; the secret itself is never stored.
type NewApiKey struct {
	ID         string
	OrgID      string
	Name       string
	Mode       string
	SecretHash []byte
	Last4      string
	Metadata   []byte
}

// CreateApiKey stores a new key and returns the stored record (without the
// secret, which storage never sees in the clear). Returning the row means the
// caller gets the server-set fields — created_at, status — in the same round
// trip, with no follow-up read.
func (s *Store) CreateApiKey(ctx context.Context, k NewApiKey) (ApiKey, error) {
	row, err := s.q.InsertApiKey(ctx, sqlcgen.InsertApiKeyParams{
		ID: k.ID, OrgID: k.OrgID, Name: k.Name, Mode: k.Mode,
		SecretHash: k.SecretHash, Last4: k.Last4, Metadata: k.Metadata,
	})
	if err != nil {
		return ApiKey{}, fmt.Errorf("storage: create api key %s: %w", k.ID, err)
	}
	return apiKeyFromRow(row), nil
}

// GetApiKeyBySecretHash resolves a presented secret's hash to its key. This is
// the authentication lookup; it returns ErrNotFound for an unknown secret.
func (s *Store) GetApiKeyBySecretHash(ctx context.Context, secretHash []byte) (ApiKey, error) {
	row, err := s.q.GetApiKeyBySecretHash(ctx, secretHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApiKey{}, ErrNotFound
	}
	if err != nil {
		return ApiKey{}, fmt.Errorf("storage: get api key by secret: %w", err)
	}
	return apiKeyFromRow(row), nil
}

// TouchApiKey records successful use for operator-visible credential hygiene.
// Authentication calls it only after the key is known to be active.
func (s *Store) TouchApiKey(ctx context.Context, id string, at time.Time) error {
	if err := s.q.TouchApiKey(ctx, sqlcgen.TouchApiKeyParams{ID: id, LastUsedAt: &at}); err != nil {
		return fmt.Errorf("storage: touch api key %s: %w", id, err)
	}
	return nil
}

// RevokeApiKey marks a key revoked. Revoking an already-revoked or missing key
// returns ErrNotFound (nothing active to revoke).
func (s *Store) RevokeApiKey(ctx context.Context, id, orgID, callerMode string) (ApiKey, error) {
	row, err := s.q.RevokeApiKey(ctx, sqlcgen.RevokeApiKeyParams{ID: id, OrgID: orgID, CallerMode: callerMode})
	if errors.Is(err, pgx.ErrNoRows) {
		return ApiKey{}, ErrNotFound
	}
	if err != nil {
		return ApiKey{}, fmt.Errorf("storage: revoke api key %s: %w", id, err)
	}
	return apiKeyFromRow(row), nil
}

// ListApiKeys returns up to limit keys for an organization, newest first. When
// afterCreated and afterID are set, it resumes strictly after that (created_at,
// id) position. The caller passes limit as page size plus one so it can tell,
// from whether the extra row came back, that another page exists.
func (s *Store) ListApiKeys(ctx context.Context, orgID, callerMode string, limit int32, afterCreated *time.Time, afterID *string) ([]ApiKey, error) {
	rows, err := s.q.ListApiKeys(ctx, sqlcgen.ListApiKeysParams{
		OrgID: orgID, CallerMode: callerMode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list api keys for %s: %w", orgID, err)
	}
	keys := make([]ApiKey, len(rows))
	for i, row := range rows {
		keys[i] = apiKeyFromRow(row)
	}
	return keys, nil
}

func apiKeyFromRow(row sqlcgen.ApiKey) ApiKey {
	return ApiKey{
		ID: row.ID, OrgID: row.OrgID, Name: row.Name, Mode: row.Mode,
		Last4: row.Last4, Status: row.Status, Metadata: row.Metadata,
		LastUsedAt: row.LastUsedAt, RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}
}

// EnsureMachineActor returns the machine actor for an API key, minting it on
// first use. The partial unique index makes minting idempotent under a race: the
// insert is a no-op if another request already created it, and the read returns
// the single winner.
func (s *Store) EnsureMachineActor(ctx context.Context, actorID, orgID, mode, displayName, apiKeyID string) (string, error) {
	if err := s.q.MintMachineActor(ctx, sqlcgen.MintMachineActorParams{
		ID: actorID, OrgID: orgID, Mode: mode, DisplayName: displayName, ApiKeyID: strPtr(apiKeyID),
	}); err != nil {
		return "", fmt.Errorf("storage: mint machine actor for key %s: %w", apiKeyID, err)
	}
	row, err := s.q.GetActorByApiKey(ctx, strPtr(apiKeyID))
	if err != nil {
		return "", fmt.Errorf("storage: read machine actor for key %s: %w", apiKeyID, err)
	}
	return row.ID, nil
}
