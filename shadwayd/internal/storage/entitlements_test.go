package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestGrantEntitlementReactivatesInPlace proves granting is an upsert: a
// re-grant reuses the row, reactivates it, and applies the new quota — it
// never stacks a second entitlement for the same scope and add-on.
func TestGrantEntitlementReactivatesInPlace(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	quota := int64(100)
	first, err := s.GrantEntitlement(ctx, orgID, "test", "email", "beta-standard", &quota)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != EntitlementActive || *first.QuotaUnits != 100 {
		t.Fatalf("granted = %+v, want active with quota 100", first)
	}

	if _, err := s.SetEntitlementStatus(ctx, orgID, "test", "email", EntitlementEnded); err != nil {
		t.Fatal(err)
	}
	bigger := int64(500)
	regranted, err := s.GrantEntitlement(ctx, orgID, "test", "email", "beta-standard", &bigger)
	if err != nil {
		t.Fatal(err)
	}
	if regranted.ID != first.ID {
		t.Fatalf("re-grant made a second entitlement: %s vs %s", regranted.ID, first.ID)
	}
	if regranted.Status != EntitlementActive || *regranted.QuotaUnits != 500 {
		t.Fatalf("re-grant = %+v, want reactivated with quota 500", regranted)
	}

	// Status changes on a scope that holds nothing are a caller error.
	_, err = s.SetEntitlementStatus(ctx, orgID, "test", "browser", EntitlementSuspended)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("set status on absent entitlement = %v, want ErrNotFound", err)
	}
}

// TestEntitledTenants proves the startup catalog sync reaches each tenant with
// an active add-on once, and skips a tenant whose add-ons all ended.
func TestEntitledTenants(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	active := seedOrg(t, s)
	ended := seedOrg(t, s)
	for _, addon := range []string{"email", "phone"} {
		if _, err := s.GrantEntitlement(ctx, active, "live", addon, "beta-standard", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.GrantEntitlement(ctx, ended, "live", "email", "beta-standard", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetEntitlementStatus(ctx, ended, "live", "email", EntitlementEnded); err != nil {
		t.Fatal(err)
	}

	tenants, err := s.EntitledTenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sawActive int
	for _, tn := range tenants {
		if tn.OrgID == ended {
			t.Errorf("tenants include %s, whose add-ons all ended", ended)
		}
		if tn == (Tenant{OrgID: active, Mode: "live"}) {
			sawActive++
		}
	}
	if sawActive != 1 {
		t.Errorf("active tenant listed %d times, want once", sawActive)
	}
}

// TestSumUsageByAddonSince proves the quota read: only the addon's capability
// family counts, and only usage inside the window.
func TestSumUsageByAddonSince(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	now := time.Now().UTC()

	records := []UsageRecord{
		{OperationID: "u1-" + mandateID, Capability: "email.send", Units: 3, At: now},
		{OperationID: "u2-" + mandateID, Capability: "email.wait", Units: 2, At: now},
		{OperationID: "u3-" + mandateID, Capability: "sms.send", Units: 10, At: now},
		{OperationID: "u4-" + mandateID, Capability: "email.send", Units: 40, At: now.AddDate(0, -2, 0)},
	}
	for i := range records {
		records[i].OrgID = orgID
		records[i].Mode = "test"
		records[i].MandateID = mandateID
		records[i].ActionClass = "write"
		if err := s.RecordUsage(ctx, records[i]); err != nil {
			t.Fatal(err)
		}
	}

	since := now.Add(-time.Hour)
	sum, err := s.SumUsageByAddonSince(ctx, orgID, "test", "email", since)
	if err != nil {
		t.Fatal(err)
	}
	if sum != 5 {
		t.Fatalf("email usage = %d, want 5 (sms and out-of-window rows excluded)", sum)
	}

	other, err := s.SumUsageByAddonSince(ctx, orgID, "test", "browser", since)
	if err != nil {
		t.Fatal(err)
	}
	if other != 0 {
		t.Fatalf("browser usage = %d, want 0", other)
	}
}

// TestSumProviderCostsSince proves the reconciliation aggregate: charges group
// by resource type and provider within the window, scoped to the tenant.
func TestSumProviderCostsSince(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	now := time.Now().UTC()

	res, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number",
		Provider: "faketel", IdempotencyKey: "cost-sum-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	costs := []ProviderCost{
		{OperationID: "c1-" + res.ID, Kind: "provision", AmountMicros: 1_000_000, OccurredAt: now},
		{OperationID: "c2-" + res.ID, Kind: "monthly", AmountMicros: 500_000, OccurredAt: now},
		{OperationID: "c3-" + res.ID, Kind: "monthly", AmountMicros: 999_000, OccurredAt: now.AddDate(0, -2, 0)},
	}
	for i := range costs {
		costs[i].OrgID = orgID
		costs[i].Mode = "test"
		costs[i].ResourceID = res.ID
		costs[i].Provider = "faketel"
		costs[i].Currency = "USD"
		if err := s.RecordProviderCost(ctx, costs[i]); err != nil {
			t.Fatal(err)
		}
	}

	summary, err := s.SumProviderCostsSince(ctx, orgID, "test", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(summary) != 1 {
		t.Fatalf("summary = %+v, want one faketel/phone_number line", summary)
	}
	line := summary[0]
	if line.ResourceType != "phone_number" || line.Provider != "faketel" || line.AmountMicros != 1_500_000 {
		t.Fatalf("line = %+v, want 1500000 micros for faketel phone_number", line)
	}
}
