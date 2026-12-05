package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestManagedResourceCreateIsIdempotent proves the provisioning front door: a
// replayed create with the same (org, mode, key) returns the ORIGINAL row, so a
// retried request can never claim a second provider-side resource, while the
// same key in another mode is a distinct request.
func TestManagedResourceCreateIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	first, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "prov-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != ResourceProvisioning {
		t.Fatalf("status = %q, want provisioning", first.Status)
	}

	replay, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "prov-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if replay.ID != first.ID {
		t.Fatalf("replay created a second resource: %s vs %s", replay.ID, first.ID)
	}

	other, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "live", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "prov-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == first.ID {
		t.Fatal("live-mode request reused the test-mode resource")
	}
}

// TestBeginManagedResourceOpValidatesTransitions proves a lifecycle command is
// checked against the row's actual status under a lock: a released resource
// cannot be re-driven, and a valid begin stamps the operation lease.
func TestBeginManagedResourceOpValidatesTransitions(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	row, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number",
		Provider: "faketel", IdempotencyKey: "num-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := s.BeginManagedResourceOp(ctx, row.ID, orgID, "test",
		ResourceReleasing, []string{ResourceProvisioning})
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Status != ResourceReleasing || claimed.OpStartedAt == nil || claimed.OpAttempts != 1 {
		t.Fatalf("claimed = status %q lease %v attempts %d, want releasing with a stamped lease",
			claimed.Status, claimed.OpStartedAt, claimed.OpAttempts)
	}

	if _, err := s.SettleManagedResource(ctx, row.ID, orgID, "test", ManagedResourceSettlement{
		Status: ResourceReleased,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.BeginManagedResourceOp(ctx, row.ID, orgID, "test",
		ResourceProvisioning, []string{ResourceFailed, ResourceSuspended})
	if !errors.Is(err, ErrInvalidResourceState) {
		t.Fatalf("begin from released = %v, want ErrInvalidResourceState", err)
	}

	// A foreign org cannot even see the row, let alone transition it.
	foreign := seedOrg(t, s)
	_, err = s.BeginManagedResourceOp(ctx, row.ID, foreign, "test",
		ResourceReleasing, []string{ResourceReleased})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-org begin = %v, want ErrNotFound", err)
	}
}

// TestClaimStalledManagedResources proves the reconciler's queue semantics: an
// in-flight row with no lease is claimable, a freshly claimed row is not (its
// driver is presumed alive), and a settled row never appears.
func TestClaimStalledManagedResources(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	stranded, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "sms_sender",
		Provider: "faketel", IdempotencyKey: "sms-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "sms_sender",
		Provider: "faketel", IdempotencyKey: "sms-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleManagedResource(ctx, settled.ID, orgID, "test", ManagedResourceSettlement{
		Status: ResourceActive,
	}); err != nil {
		t.Fatal(err)
	}

	// The claim scans the whole table, so other tests' rows may ride along;
	// assert on membership, not the exact set.
	claimed, err := s.ClaimStalledManagedResources(ctx, time.Now().UTC(), 100)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[string]ManagedResource, len(claimed))
	for _, r := range claimed {
		ids[r.ID] = r
	}
	got, ok := ids[stranded.ID]
	if !ok {
		t.Fatalf("stranded row %s was not claimed", stranded.ID)
	}
	if got.OpStartedAt == nil || got.OpAttempts != 1 {
		t.Fatalf("claim did not stamp the lease: %+v", got)
	}
	if _, ok := ids[settled.ID]; ok {
		t.Fatal("settled row was claimed for reconciliation")
	}

	// Immediately re-claiming with a past cutoff must skip the fresh lease.
	reclaimed, err := s.ClaimStalledManagedResources(ctx, time.Now().UTC().Add(-time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reclaimed {
		if r.ID == stranded.ID {
			t.Fatal("freshly leased row was reclaimed")
		}
	}
}

// TestSettleClearsSecretsWhenAsked proves the release write drops ciphertext:
// nil settlement fields null the columns rather than carrying old bytes along.
func TestSettleClearsSecretsWhenAsked(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	row, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "browser_pool",
		Provider: "fakebrowse", IdempotencyKey: "brw-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	active, err := s.SettleManagedResource(ctx, row.ID, orgID, "test", ManagedResourceSettlement{
		Status:                ResourceActive,
		ExternalRefCiphertext: []byte("sealed-ref"),
		CredentialsCiphertext: []byte("sealed-creds"),
		WebhookConfigured:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(active.ExternalRefCiphertext) == 0 || len(active.CredentialsCiphertext) == 0 {
		t.Fatal("settle dropped ciphertext it was given")
	}

	released, err := s.SettleManagedResource(ctx, row.ID, orgID, "test", ManagedResourceSettlement{
		Status: ResourceReleased,
	})
	if err != nil {
		t.Fatal(err)
	}
	if released.ExternalRefCiphertext != nil || released.CredentialsCiphertext != nil {
		t.Fatal("release settlement kept provider secrets")
	}
}

// TestListManagedResourcesScopesAndFilters proves the operator listing is
// tenant-scoped and its type/status filters narrow correctly.
func TestListManagedResourcesScopesAndFilters(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	foreign := seedOrg(t, s)

	inbox, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "l-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	number, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number",
		Provider: "faketel", IdempotencyKey: "l-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleManagedResource(ctx, number.ID, orgID, "test", ManagedResourceSettlement{
		Status: ResourceActive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: foreign, Mode: "test", ResourceType: "email_inbox",
		Provider: "fakemail", IdempotencyKey: "l-1",
	}); err != nil {
		t.Fatal(err)
	}

	all, err := s.ListManagedResources(ctx, orgID, "test", ManagedResourceFilter{}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("unfiltered list = %d rows, want 2", len(all))
	}
	for _, r := range all {
		if r.OrgID != orgID {
			t.Fatalf("listing leaked a foreign row: %+v", r)
		}
	}

	inboxes, err := s.ListManagedResources(ctx, orgID, "test",
		ManagedResourceFilter{ResourceTypes: []string{"email_inbox"}}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(inboxes) != 1 || inboxes[0].ID != inbox.ID {
		t.Fatalf("type filter = %+v, want just %s", inboxes, inbox.ID)
	}

	active, err := s.ListManagedResources(ctx, orgID, "test",
		ManagedResourceFilter{Statuses: []string{ResourceActive}}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].ID != number.ID {
		t.Fatalf("status filter = %+v, want just %s", active, number.ID)
	}
}

// TestRecordProviderCostIsIdempotent proves a replayed operation cannot
// double-count a provider charge.
func TestRecordProviderCostIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	row, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number",
		Provider: "faketel", IdempotencyKey: "cost-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	cost := ProviderCost{
		OperationID: "provision:" + row.ID, OrgID: orgID, Mode: "test",
		ResourceID: row.ID, Provider: "faketel", Kind: "provision",
		AmountMicros: 1_150_000, Currency: "USD", OccurredAt: time.Now().UTC(),
	}
	if err := s.RecordProviderCost(ctx, cost); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProviderCost(ctx, cost); err != nil {
		t.Fatal(err)
	}
	costs, err := s.ListProviderCostsByResource(ctx, row.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(costs) != 1 {
		t.Fatalf("replayed cost recorded %d rows, want 1", len(costs))
	}
	if costs[0].AmountMicros != 1_150_000 || costs[0].Kind != "provision" {
		t.Fatalf("cost row = %+v", costs[0])
	}
}
