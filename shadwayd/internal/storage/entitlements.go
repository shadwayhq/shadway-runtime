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

// Entitlement statuses. active permits execution; suspended blocks it
// retryably (an operator or billing hold); ended blocks it terminally until a
// re-grant reactivates the row.
const (
	EntitlementActive    = "active"
	EntitlementSuspended = "suspended"
	EntitlementEnded     = "ended"
)

// Entitlement is one add-on a tenant scope holds. QuotaUnits nil means
// unmetered; otherwise it is the allowance per UTC calendar month, checked
// against usage_records.
type Entitlement struct {
	ID         string
	OrgID      string
	Mode       string
	Addon      string
	Plan       string
	Status     string
	QuotaUnits *int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// GrantEntitlement grants (or re-grants) an add-on. Granting an add-on the
// scope already holds reactivates the existing row with the new plan and
// quota, so a grant is idempotent and never stacks a second entitlement.
func (s *Store) GrantEntitlement(ctx context.Context, orgID, mode, addon, plan string, quotaUnits *int64) (Entitlement, error) {
	row, err := s.q.UpsertEntitlement(ctx, sqlcgen.UpsertEntitlementParams{
		ID: ids.New("ent"), OrgID: orgID, Mode: mode, Addon: addon,
		Plan: plan, QuotaUnits: quotaUnits,
	})
	if err != nil {
		return Entitlement{}, fmt.Errorf("storage: grant entitlement %s/%s: %w", addon, mode, err)
	}
	return entitlementFromRow(row), nil
}

// GetEntitlement reads one add-on's entitlement within a tenant scope.
func (s *Store) GetEntitlement(ctx context.Context, orgID, mode, addon string) (Entitlement, error) {
	row, err := s.q.GetEntitlement(ctx, sqlcgen.GetEntitlementParams{OrgID: orgID, Mode: mode, Addon: addon})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entitlement{}, ErrNotFound
	}
	if err != nil {
		return Entitlement{}, fmt.Errorf("storage: get entitlement %s/%s: %w", addon, mode, err)
	}
	return entitlementFromRow(row), nil
}

// ListEntitlements returns every entitlement a tenant scope holds.
func (s *Store) ListEntitlements(ctx context.Context, orgID, mode string) ([]Entitlement, error) {
	rows, err := s.q.ListEntitlements(ctx, sqlcgen.ListEntitlementsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list entitlements for %s/%s: %w", orgID, mode, err)
	}
	out := make([]Entitlement, len(rows))
	for i, row := range rows {
		out[i] = entitlementFromRow(row)
	}
	return out, nil
}

// Tenant is one workspace in one mode.
type Tenant struct {
	OrgID string
	Mode  string
}

// EntitledTenants lists every tenant holding at least one active add-on.
func (s *Store) EntitledTenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.q.ListEntitledTenants(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list entitled tenants: %w", err)
	}
	out := make([]Tenant, len(rows))
	for i, row := range rows {
		out[i] = Tenant{OrgID: row.OrgID, Mode: row.Mode}
	}
	return out, nil
}

// SetEntitlementStatus transitions an entitlement's status.
func (s *Store) SetEntitlementStatus(ctx context.Context, orgID, mode, addon, status string) (Entitlement, error) {
	row, err := s.q.SetEntitlementStatus(ctx, sqlcgen.SetEntitlementStatusParams{
		OrgID: orgID, Mode: mode, Addon: addon, Status: status,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Entitlement{}, ErrNotFound
	}
	if err != nil {
		return Entitlement{}, fmt.Errorf("storage: set entitlement %s/%s to %s: %w", addon, mode, status, err)
	}
	return entitlementFromRow(row), nil
}

// SumUsageByAddonSince totals metered units for one capability family (the
// namespace before the first dot) since the window start — the quota check's
// read side.
func (s *Store) SumUsageByAddonSince(ctx context.Context, orgID, mode, addon string, since time.Time) (int64, error) {
	sum, err := s.q.SumUsageByAddonSince(ctx, sqlcgen.SumUsageByAddonSinceParams{
		OrgID: orgID, Mode: mode, Capability: addon, At: since,
	})
	if err != nil {
		return 0, fmt.Errorf("storage: sum usage for %s/%s: %w", addon, mode, err)
	}
	return sum, nil
}

// ProviderCostSummary is one aggregated line of provider spend: everything a
// provider charged for one resource type in one currency.
type ProviderCostSummary struct {
	AmountDecimal string
	UnknownCount  int64
	ResourceType  string
	Provider      string
	Currency      string
	AmountMicros  int64
}

// SumProviderCostsSince aggregates provider charges by resource type for the
// operator invoice-reconciliation report.
func (s *Store) SumProviderCostsSince(ctx context.Context, orgID, mode string, since time.Time) ([]ProviderCostSummary, error) {
	rows, err := s.q.SumProviderCostsByTypeSince(ctx, sqlcgen.SumProviderCostsByTypeSinceParams{
		OrgID: orgID, Mode: mode, OccurredAt: since,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: sum provider costs for %s/%s: %w", orgID, mode, err)
	}
	out := make([]ProviderCostSummary, len(rows))
	for i, row := range rows {
		out[i] = ProviderCostSummary{
			ResourceType: row.ResourceType, Provider: row.Provider,
			Currency: row.Currency, AmountMicros: row.AmountMicros, AmountDecimal: row.AmountDecimal, UnknownCount: row.UnknownCount,
		}
	}
	return out, nil
}

func entitlementFromRow(row sqlcgen.Entitlement) Entitlement {
	return Entitlement{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Addon: row.Addon,
		Plan: row.Plan, Status: row.Status, QuotaUnits: row.QuotaUnits,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// OrganizationIDs lists every workspace, for one-time grants that reach the
// workspaces admitted before a capability existed.
func (s *Store) OrganizationIDs(ctx context.Context) ([]string, error) {
	ids, err := s.q.ListOrganizationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list organizations: %w", err)
	}
	return ids, nil
}
