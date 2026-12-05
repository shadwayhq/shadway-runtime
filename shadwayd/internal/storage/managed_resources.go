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

// Managed-resource statuses. provisioning and releasing are in-flight — a crash
// can strand them, and the reconciler re-drives exactly those two — while the
// rest are settled; released is terminal.
const (
	ResourceProvisioning = "provisioning"
	ResourceActive       = "active"
	ResourceSuspended    = "suspended"
	ResourceFailed       = "failed"
	ResourceReleasing    = "releasing"
	ResourceReleased     = "released"
)

// ManagedResource is one provider-side resource Shadway operates for a tenant.
// Provider identifiers and credentials appear only as ciphertext; the
// provisioning service is the sole holder of the cipher that opens them.
type ManagedResource struct {
	ID                      string
	OrgID                   string
	Mode                    string
	ResourceType            string
	Provider                string
	Status                  string
	IdempotencyKey          string
	ExternalRefCiphertext   []byte
	CredentialsCiphertext   []byte
	WebhookSecretCiphertext []byte
	WebhookConfigured       bool
	Attributes              []byte
	LastError               string
	OpStartedAt             *time.Time
	OpAttempts              int32
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// NewManagedResource holds the fields to open a provisioning record.
type NewManagedResource struct {
	OrgID          string
	Mode           string
	ResourceType   string
	Provider       string
	IdempotencyKey string
	Attributes     []byte
}

// CreateManagedResource opens a record in status provisioning, idempotently: a
// replay with the same (org, mode, idempotency key) returns the original row
// untouched, so a retried provision can never claim a second provider resource.
func (s *Store) CreateManagedResource(ctx context.Context, n NewManagedResource) (ManagedResource, error) {
	attrs := n.Attributes
	if attrs == nil {
		attrs = []byte(`{}`)
	}
	row, err := s.q.InsertManagedResource(ctx, sqlcgen.InsertManagedResourceParams{
		ID: ids.New("mr"), OrgID: n.OrgID, Mode: n.Mode, ResourceType: n.ResourceType,
		Provider: n.Provider, IdempotencyKey: n.IdempotencyKey, Attributes: attrs,
	})
	if err != nil {
		return ManagedResource{}, fmt.Errorf("storage: create managed resource: %w", err)
	}
	return managedResourceFromRow(row), nil
}

// GetManagedResource reads one resource within an organization and mode.
func (s *Store) GetManagedResource(ctx context.Context, id, orgID, mode string) (ManagedResource, error) {
	row, err := s.q.GetManagedResource(ctx, sqlcgen.GetManagedResourceParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedResource{}, ErrNotFound
	}
	if err != nil {
		return ManagedResource{}, fmt.Errorf("storage: get managed resource %s: %w", id, err)
	}
	return managedResourceFromRow(row), nil
}

// OwnedActiveResource returns the newest active resource of resourceType that
// actorID connected. ErrNotFound when they have none: a teammate's resource never
// stands in for theirs.
func (s *Store) OwnedActiveResource(ctx context.Context, orgID, mode, resourceType, actorID string) (ManagedResource, error) {
	row, err := s.q.OwnedActiveResource(ctx, sqlcgen.OwnedActiveResourceParams{
		ActorID: actorID, OrgID: orgID, Mode: mode, ResourceType: resourceType,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedResource{}, ErrNotFound
	}
	if err != nil {
		return ManagedResource{}, fmt.Errorf("storage: owned %s for %s: %w", resourceType, actorID, err)
	}
	return managedResourceFromRow(row), nil
}

// GetEmailInboxByConnectionID resolves a Composio connection id to its active
// inbox resource and tenant — the ingress edge's first step in scoping an inbound
// reply to the mailbox it actually arrived in, before trusting any forgeable
// Message-ID. ErrNotFound when no active inbox carries that connection id.
func (s *Store) GetEmailInboxByConnectionID(ctx context.Context, connectionID string) (ManagedResource, error) {
	row, err := s.q.GetEmailInboxByConnectionID(ctx, connectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedResource{}, ErrNotFound
	}
	if err != nil {
		return ManagedResource{}, fmt.Errorf("storage: get email inbox by connection %s: %w", connectionID, err)
	}
	return managedResourceFromRow(row), nil
}

// ManagedResourceFilter narrows a listing. Empty slices mean no filter.
type ManagedResourceFilter struct {
	ResourceTypes []string
	Statuses      []string
}

// ListManagedResources returns up to limit resources for a tenant scope, newest
// first, resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListManagedResources(ctx context.Context, orgID, mode string, f ManagedResourceFilter, limit int32, afterCreated *time.Time, afterID *string) ([]ManagedResource, error) {
	types := f.ResourceTypes
	if types == nil {
		types = []string{}
	}
	statuses := f.Statuses
	if statuses == nil {
		statuses = []string{}
	}
	rows, err := s.q.ListManagedResources(ctx, sqlcgen.ListManagedResourcesParams{
		OrgID: orgID, Mode: mode, ResourceTypes: types, Statuses: statuses,
		AfterCreated: afterCreated, AfterID: afterID, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list managed resources for %s/%s: %w", orgID, mode, err)
	}
	out := make([]ManagedResource, len(rows))
	for i, row := range rows {
		out[i] = managedResourceFromRow(row)
	}
	return out, nil
}

// ManagedResourceSettlement is the terminal write of one operation: the status
// the resource settles into and everything the operation produced. Nil
// ciphertexts CLEAR the stored values — that is how release drops credentials.
type ManagedResourceSettlement struct {
	Status                  string
	ExternalRefCiphertext   []byte
	CredentialsCiphertext   []byte
	WebhookSecretCiphertext []byte
	WebhookConfigured       bool
	Attributes              []byte
	LastError               string
}

// SettleManagedResource applies a settlement and clears the operation lease.
func (s *Store) SettleManagedResource(ctx context.Context, id, orgID, mode string, set ManagedResourceSettlement) (ManagedResource, error) {
	attrs := set.Attributes
	if attrs == nil {
		attrs = []byte(`{}`)
	}
	row, err := s.q.UpdateManagedResourceState(ctx, sqlcgen.UpdateManagedResourceStateParams{
		ID: id, OrgID: orgID, Mode: mode, Status: set.Status,
		ExternalRefCiphertext:   set.ExternalRefCiphertext,
		CredentialsCiphertext:   set.CredentialsCiphertext,
		WebhookSecretCiphertext: set.WebhookSecretCiphertext,
		WebhookConfigured:       set.WebhookConfigured,
		Attributes:              attrs,
		LastError:               set.LastError,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ManagedResource{}, ErrNotFound
	}
	if err != nil {
		return ManagedResource{}, fmt.Errorf("storage: settle managed resource %s: %w", id, err)
	}
	return managedResourceFromRow(row), nil
}

// BeginManagedResourceOp moves a resource into an in-flight status (provisioning
// or releasing) and claims its lease for the calling driver. The transition is
// validated under a row lock: from names the statuses the operation may start
// from, so a stale operator command loses to the state the row is actually in.
func (s *Store) BeginManagedResourceOp(ctx context.Context, id, orgID, mode, inflight string, from []string) (ManagedResource, error) {
	var out sqlcgen.ManagedResource
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetManagedResourceForUpdate(ctx, sqlcgen.GetManagedResourceForUpdateParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock managed resource %s: %w", id, err)
		}
		allowed := false
		for _, f := range from {
			if cur.Status == f {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("%w: resource %s is %s", ErrInvalidResourceState, id, cur.Status)
		}
		out, err = q.MarkManagedResourceInFlight(ctx, sqlcgen.MarkManagedResourceInFlightParams{
			ID: id, OrgID: orgID, Mode: mode, Status: inflight,
		})
		if err != nil {
			return fmt.Errorf("storage: mark managed resource %s in flight: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return ManagedResource{}, err
	}
	return managedResourceFromRow(out), nil
}

// ErrInvalidResourceState marks a lifecycle command that the resource's current
// status does not permit. Callers match it to answer with a stable API/CLI
// error instead of a plain failure.
var ErrInvalidResourceState = errors.New("storage: invalid managed resource state")

// ClaimStalledManagedResources claims up to batch in-flight resources whose
// lease is absent or older than staleBefore — work whose driver has plausibly
// died. SKIP LOCKED keeps concurrent reconcilers from double-driving a row.
func (s *Store) ClaimStalledManagedResources(ctx context.Context, staleBefore time.Time, batch int32) ([]ManagedResource, error) {
	rows, err := s.q.ClaimStalledManagedResources(ctx, sqlcgen.ClaimStalledManagedResourcesParams{
		StaleBefore: staleBefore, Batch: batch,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: claim stalled managed resources: %w", err)
	}
	out := make([]ManagedResource, len(rows))
	for i, row := range rows {
		out[i] = managedResourceFromRow(row)
	}
	return out, nil
}

// ProviderCost is one charge a provider levies on us for a managed resource.
type ProviderCost struct {
	ComponentID   string // Stable identity for each component or correction.
	AmountDecimal string // Exact currency amount, including sub-micro precision.
	Unknown       bool   // Provider has not supplied a cost; distinct from zero.
	CorrectionOf  string
	OperationID   string
	OrgID         string
	Mode          string
	ResourceID    string
	Provider      string
	Kind          string
	AmountMicros  int64
	Currency      string
	OccurredAt    time.Time
}

// RecordProviderCost writes one cost row, once per operation id, so a replayed
// operation never double-counts a provider charge.
func (s *Store) RecordProviderCost(ctx context.Context, c ProviderCost) error {
	return recordProviderCost(ctx, s.q, c)
}

func recordProviderCost(ctx context.Context, q *sqlcgen.Queries, c ProviderCost) error {
	key, source := c.ComponentID, c.OperationID
	if key == "" {
		key, source = c.OperationID, ""
	}
	if c.Unknown && (c.AmountDecimal != "" || c.AmountMicros != 0) {
		return errors.New("storage: unknown cost cannot have an amount")
	}
	if err := q.RecordProviderCost(ctx, sqlcgen.RecordProviderCostParams{
		OperationID: key, SourceOperationID: source, AmountDecimal: strPtr(c.AmountDecimal), CostKnown: !c.Unknown, CorrectionOf: strPtr(c.CorrectionOf), OrgID: c.OrgID, Mode: c.Mode,
		ResourceID: strPtr(c.ResourceID), Provider: c.Provider, Kind: c.Kind,
		AmountMicros: c.AmountMicros, Currency: c.Currency, OccurredAt: c.OccurredAt,
	}); err != nil {
		return fmt.Errorf("storage: record provider cost %s: %w", c.OperationID, err)
	}
	return nil
}

// ListProviderCostsByResource returns every recorded charge for one resource,
// newest first — an operator inspection surface, not a public one.
func (s *Store) ListProviderCostsByResource(ctx context.Context, resourceID, orgID, mode string) ([]ProviderCost, error) {
	rows, err := s.q.ListProviderCostsByResource(ctx, sqlcgen.ListProviderCostsByResourceParams{
		ResourceID: strPtr(resourceID), OrgID: orgID, Mode: mode,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list provider costs for %s: %w", resourceID, err)
	}
	out := make([]ProviderCost, len(rows))
	for i, row := range rows {
		out[i] = ProviderCost{
			OperationID: row.OperationID, Unknown: !row.CostKnown, CorrectionOf: derefStr(row.CorrectionOf), OrgID: row.OrgID, Mode: row.Mode,
			ResourceID: derefStr(row.ResourceID), Provider: row.Provider, Kind: row.Kind,
			AmountMicros: row.AmountMicros, Currency: row.Currency, OccurredAt: row.OccurredAt,
		}
		if row.SourceOperationID != "" {
			out[i].ComponentID = row.OperationID
			out[i].OperationID = row.SourceOperationID
		}
		if row.AmountDecimal.Valid {
			value, err := row.AmountDecimal.Value()
			if err != nil {
				return nil, fmt.Errorf("storage: decode exact cost: %w", err)
			}
			out[i].AmountDecimal, _ = value.(string)
		}
	}
	return out, nil
}

func managedResourceFromRow(row sqlcgen.ManagedResource) ManagedResource {
	return ManagedResource{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode,
		ResourceType: row.ResourceType, Provider: row.Provider, Status: row.Status,
		IdempotencyKey:          row.IdempotencyKey,
		ExternalRefCiphertext:   row.ExternalRefCiphertext,
		CredentialsCiphertext:   row.CredentialsCiphertext,
		WebhookSecretCiphertext: row.WebhookSecretCiphertext,
		WebhookConfigured:       row.WebhookConfigured,
		Attributes:              row.Attributes,
		LastError:               row.LastError,
		OpStartedAt:             row.OpStartedAt,
		OpAttempts:              row.OpAttempts,
		CreatedAt:               row.CreatedAt,
		UpdatedAt:               row.UpdatedAt,
	}
}
