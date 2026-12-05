package storage

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// admitForTest provisions a federated principal the way an accepted invitation
// does; authentication alone never creates a tenant.
func admitForTest(ctx context.Context, s *Store, externalOrg, user, name string) (FederatedPrincipal, error) {
	var out FederatedPrincipal
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		var err error
		out, err = provisionFederated(ctx, q, "clerk", externalOrg, user, name, "User", "live", "2026-08-12")
		return err
	})
	return out, err
}

func TestFederatedIdentityIsStableAndTenantScoped(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	externalOrg := ids.New("external")
	if _, err := s.ResolveFederatedPrincipal(ctx, "clerk", externalOrg, "user", "Org", "User", "live", "2026-08-12"); !errors.Is(err, ErrAccessRequired) {
		t.Fatalf("unadmitted identity resolved: %v", err)
	}
	const callers = 12
	results := make([]FederatedPrincipal, callers)
	failures := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], failures[i] = admitForTest(ctx, s, externalOrg, "user", "Org")
		}()
	}
	wg.Wait()
	for i, err := range failures {
		if err != nil {
			t.Fatal(err)
		}
		if results[i] != results[0] {
			t.Fatal("concurrent admissions minted different identities")
		}
	}
	resolved, err := s.ResolveFederatedPrincipal(ctx, "clerk", externalOrg, "user", "Org", "User", "live", "2026-08-12")
	if err != nil || resolved != results[0] {
		t.Fatalf("admitted identity resolved to %+v, %v", resolved, err)
	}
	other, err := admitForTest(ctx, s, ids.New("external"), "user", "Other")
	if err != nil {
		t.Fatal(err)
	}
	if other.OrgID == results[0].OrgID || other.ActorID == results[0].ActorID {
		t.Fatal("organization switch reused another tenant's principal")
	}
	var actorType string
	if err := s.pool.QueryRow(ctx, `select type from actors where id=$1`, results[0].ActorID).Scan(&actorType); err != nil {
		t.Fatal(err)
	}
	if actorType != "human" {
		t.Fatalf("actor type=%s", actorType)
	}
	if _, err := admitForTest(ctx, s, "", "user", "Org"); err == nil {
		t.Fatal("empty identity accepted")
	}
}
