package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrDomainClaimed marks a sending domain another resource already owns in the
// shared managed account. The email provisioner matches it to record a clean
// provisioning failure ("domain already claimed") instead of a raw conflict.
var ErrDomainClaimed = errors.New("storage: sending domain already claimed")

// ClaimEmailDomain takes ownership of a sending domain for one resource, before
// any provider call. The claim is insert-once and canonical (the caller
// normalizes the domain first). A replay by the same resource is a no-op; a
// different resource claiming the same domain is ErrDomainClaimed.
func (s *Store) ClaimEmailDomain(ctx context.Context, domain, orgID, mode, resourceID string) error {
	_, err := s.q.ClaimEmailDomain(ctx, sqlcgen.ClaimEmailDomainParams{
		Domain: domain, OrgID: orgID, Mode: mode, ResourceID: resourceID,
	})
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("storage: claim email domain %q: %w", domain, err)
	}
	// The domain is already claimed: a replay by the same resource is fine; any
	// other resource is a genuine cross-tenant collision.
	existing, getErr := s.q.GetEmailDomainClaim(ctx, domain)
	if getErr != nil {
		return fmt.Errorf("storage: read email domain claim %q: %w", domain, getErr)
	}
	if existing.ResourceID == resourceID {
		return nil
	}
	return fmt.Errorf("%w: %q", ErrDomainClaimed, domain)
}

// ReleaseEmailDomainClaim drops a resource's domain claim so the domain is free
// to be claimed again. It is idempotent: releasing an absent claim is a no-op.
func (s *Store) ReleaseEmailDomainClaim(ctx context.Context, resourceID string) error {
	if err := s.q.DeleteEmailDomainClaimByResource(ctx, resourceID); err != nil {
		return fmt.Errorf("storage: release email domain claim for %s: %w", resourceID, err)
	}
	return nil
}
