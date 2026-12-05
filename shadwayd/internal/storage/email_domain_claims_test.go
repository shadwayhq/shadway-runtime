package storage

import (
	"context"
	"errors"
	"testing"
)

// TestClaimEmailDomainIsExclusive proves the domain claim's whole point: the same
// resource may re-claim its domain idempotently, but a different resource claiming
// the same domain is refused with ErrDomainClaimed — the guard that stops two
// tenants from provisioning one domain in the shared managed account.
func TestClaimEmailDomainIsExclusive(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgA := seedOrg(t, s)
	orgB := seedOrg(t, s)
	resA := seedResource(t, s, orgA, "sender-a")
	resB := seedResource(t, s, orgB, "sender-b")
	domain := "acme-" + resA + ".example.com"

	if err := s.ClaimEmailDomain(ctx, domain, orgA, "test", resA); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	// A replay by the same resource is a no-op, not a conflict.
	if err := s.ClaimEmailDomain(ctx, domain, orgA, "test", resA); err != nil {
		t.Fatalf("replay claim: %v", err)
	}
	// A different resource cannot seize it.
	if err := s.ClaimEmailDomain(ctx, domain, orgB, "test", resB); !errors.Is(err, ErrDomainClaimed) {
		t.Fatalf("cross-tenant claim = %v, want ErrDomainClaimed", err)
	}

	// Releasing frees the domain for a fresh claim.
	if err := s.ReleaseEmailDomainClaim(ctx, resA); err != nil {
		t.Fatalf("release: %v", err)
	}
	if err := s.ClaimEmailDomain(ctx, domain, orgB, "test", resB); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}
