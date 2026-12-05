package storage

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestBillingMeasurementsReplayAndQuota(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	action := UsageRecord{OperationID: mandate + ":action", OrgID: org, MandateID: mandate, Mode: "test", Capability: "browser.run", Units: 1, At: time.Now().UTC()}
	if err := s.RecordUsage(ctx, action); err != nil {
		t.Fatal(err)
	}
	measured := action
	measured.MeasurementID, measured.Meter, measured.Unit, measured.Units = mandate+":duration", "browser_duration", "millisecond", 60001
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = s.RecordUsage(ctx, measured) }()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	measured.Units++
	if err := s.RecordUsage(ctx, measured); err == nil {
		t.Fatal("changed replay accepted")
	}
	n, err := s.SumUsageByMandate(ctx, mandate)
	if err != nil || n != 1 {
		t.Fatalf("action count = %d, %v", n, err)
	}
	n, err = s.SumUsageByAddonSince(ctx, org, "test", "browser", action.At.Add(-time.Second))
	if err != nil || n != 1 {
		t.Fatalf("addon count = %d, %v", n, err)
	}
	var exports int
	if err := s.pool.QueryRow(ctx, "select count(*) from billing_outbox b join usage_records u on u.operation_id=b.usage_id where u.org_id=$1", org).Scan(&exports); err != nil || exports != 0 {
		t.Fatalf("test exports = %d, %v", exports, err)
	}
	if _, err := s.pool.Exec(ctx, "update usage_records set units=0 where operation_id=$1", action.OperationID); err == nil {
		t.Fatal("append-only protection lost")
	}
}

func TestBillingExportAtomicityAndLeases(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	u := UsageRecord{OperationID: mandate + ":live", OrgID: org, MandateID: mandate, Mode: "live", Units: 1, At: time.Now().UTC()}
	for range 2 {
		if err := s.RecordUsage(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.pool.QueryRow(ctx, "select count(*) from billing_outbox where usage_id=$1", u.OperationID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox = %d, %v", n, err)
	}
	batch, err := s.LeaseBillingExports(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, item := range batch.Items {
		if item.UsageID != u.OperationID {
			continue
		}
		found = true
		ids := []string{item.UsageID}
		if err := s.SettleBillingExports(ctx, "wrong", BillingExportDelivered, "", ids); err != ErrBillingLeaseLost {
			t.Fatalf("stale settle: %v", err)
		}
		if err := s.SettleBillingExports(ctx, batch.LeaseToken, BillingExportDelivered, "", ids); err != nil {
			t.Fatal(err)
		}
		if err := s.SettleBillingExports(ctx, batch.LeaseToken, BillingExportDelivered, "", ids); err != ErrBillingLeaseLost {
			t.Fatalf("duplicate settle: %v", err)
		}
	}
	if !found {
		t.Fatal("live usage not leased")
	}
}

func TestBillingCostComponentsAndUnknown(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	at := time.Now().UTC()
	c := ProviderCost{OperationID: org + ":op", ComponentID: org + ":input", OrgID: org, Mode: "test", Provider: "model", Kind: "inference", Currency: "USD", AmountDecimal: "0.000000125", OccurredAt: at}
	for range 2 {
		if err := s.RecordProviderCost(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	c.ComponentID = org + ":output"
	c.AmountDecimal = "0.000000250"
	if err := s.RecordProviderCost(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.ComponentID = org + ":unknown"
	c.AmountDecimal = ""
	c.Unknown = true
	if err := s.RecordProviderCost(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SumProviderCostsSince(ctx, org, "test", at.Add(-time.Second))
	if err != nil || len(rows) != 1 {
		t.Fatalf("summary = %+v, %v", rows, err)
	}
	if rows[0].AmountDecimal != "0.000000375" || rows[0].UnknownCount != 1 {
		t.Fatalf("summary = %+v", rows[0])
	}
	c.Unknown = false
	c.AmountDecimal = "1"
	if err := s.RecordProviderCost(ctx, c); err == nil {
		t.Fatal("changed cost replay accepted")
	}
}

func TestSMSSendIntentSurvivesUncertainty(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	hash := make([]byte, 32)
	key := org + ":sms"
	result, claimed, err := s.ClaimSMSSend(ctx, key, org, "test", hash)
	if err != nil || !claimed || len(result) != 0 {
		t.Fatalf("claim=%v result=%s err=%v", claimed, result, err)
	}
	result, claimed, err = s.ClaimSMSSend(ctx, key, org, "test", hash)
	if err != nil || claimed || len(result) != 0 {
		t.Fatalf("uncertain replay=%v result=%s err=%v", claimed, result, err)
	}
	hash[0] = 1
	if _, _, err := s.ClaimSMSSend(ctx, key, org, "test", hash); err == nil {
		t.Fatal("changed SMS request accepted")
	}
	hash[0] = 0
	if err := s.CompleteSMSSend(ctx, key, org, "test", []byte(`{"OK":true}`)); err != nil {
		t.Fatal(err)
	}
	result, claimed, err = s.ClaimSMSSend(ctx, key, org, "test", hash)
	if err != nil || claimed || len(result) == 0 {
		t.Fatalf("completed replay=%v result=%s err=%v", claimed, result, err)
	}
}

func TestSMSSendObservationPreservesEvidenceWithoutCompleting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	other := seedOrg(t, s)
	key := org + ":uncertain-sms"
	hash := make([]byte, 32)
	if _, fresh, err := s.ClaimSMSSend(ctx, key, org, "live", hash); err != nil || !fresh {
		t.Fatalf("claim fresh=%v err=%v", fresh, err)
	}
	observation := json.RawMessage(`{"indeterminate":true,"proof":"sms://message/m1","output":{"message_id":"m1"}}`)
	sameJSON := func(a, b json.RawMessage) bool {
		var first, second any
		return json.Unmarshal(a, &first) == nil && json.Unmarshal(b, &second) == nil && reflect.DeepEqual(first, second)
	}
	if err := s.ObserveSMSSend(ctx, key, other, "live", observation); err == nil {
		t.Fatal("other tenant recorded SMS observation")
	}
	if err := s.ObserveSMSSend(ctx, key, org, "live", observation); err != nil {
		t.Fatal(err)
	}
	previous, fresh, err := s.ClaimSMSSend(ctx, key, org, "live", hash)
	if err != nil || fresh || !sameJSON(previous, observation) {
		t.Fatalf("observation replay fresh=%v result=%s err=%v", fresh, previous, err)
	}
	if owned, err := s.OwnsSMSMessage(ctx, org, "live", "m1"); err != nil || owned {
		t.Fatal("uncertain observation established message ownership")
	}
	if err := s.ObserveSMSSend(ctx, key, org, "live", json.RawMessage(`{"changed":true}`)); err == nil {
		t.Fatal("SMS observation was overwritten")
	}
	if _, err := s.pool.Exec(ctx, `update sms_send_intents set observation='{"changed":true}' where idempotency_key=$1`, key); err == nil {
		t.Fatal("SMS observation bypassed immutable guard")
	}
	final := json.RawMessage(`{"ok":true,"output":{"message_id":"m1","segments":2}}`)
	if err := s.CompleteSMSSend(ctx, key, org, "live", final); err != nil {
		t.Fatal(err)
	}
	previous, fresh, err = s.ClaimSMSSend(ctx, key, org, "live", hash)
	if err != nil || fresh || !sameJSON(previous, final) {
		t.Fatalf("resolved replay fresh=%v result=%s err=%v", fresh, previous, err)
	}
}

func TestLegacyMeteringReplayPreservesOccurrence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	occurredAt := time.Date(2026, time.August, 31, 23, 59, 59, 0, time.UTC)
	usage := UsageRecord{
		OperationID: mandate + ":legacy", OrgID: org, Mode: "test",
		MandateID: mandate, Units: 1, At: occurredAt,
	}
	cost := ProviderCost{
		OperationID: usage.OperationID, OrgID: org, Mode: "test",
		Provider: "test", Kind: "send", AmountMicros: 10, Currency: "USD", OccurredAt: occurredAt,
	}
	if err := s.RecordUsage(ctx, usage); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProviderCost(ctx, cost); err != nil {
		t.Fatal(err)
	}
	usage.At = occurredAt.Add(24 * time.Hour)
	cost.OccurredAt = usage.At
	if err := s.RecordUsage(ctx, usage); err != nil {
		t.Fatalf("legacy usage replay: %v", err)
	}
	if err := s.RecordProviderCost(ctx, cost); err != nil {
		t.Fatalf("legacy cost replay: %v", err)
	}
	var usageAt, costAt time.Time
	if err := s.pool.QueryRow(ctx, `select u.at, c.occurred_at from usage_records u
  join provider_costs c using (operation_id) where u.operation_id=$1`, usage.OperationID).Scan(&usageAt, &costAt); err != nil {
		t.Fatal(err)
	}
	if !usageAt.Equal(occurredAt) || !costAt.Equal(occurredAt) {
		t.Fatalf("occurrence changed: usage=%v cost=%v", usageAt, costAt)
	}
	usage.Units++
	if err := s.RecordUsage(ctx, usage); err == nil {
		t.Fatal("changed legacy quantity accepted")
	}
	cost.AmountMicros++
	if err := s.RecordProviderCost(ctx, cost); err == nil {
		t.Fatal("changed legacy cost accepted")
	}
}

func TestExplicitMeasurementReplayRejectsChangedOccurrence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	usage := UsageRecord{
		MeasurementID: mandate + ":duration", OperationID: mandate + ":operation", OrgID: org,
		Mode: "test", MandateID: mandate, Meter: "browser_duration", Unit: "millisecond",
		Units: 1000, At: time.Now().UTC(),
	}
	cost := ProviderCost{
		ComponentID: mandate + ":component", OperationID: usage.OperationID, OrgID: org,
		Mode: "test", Provider: "test", Kind: "duration", Currency: "USD", OccurredAt: usage.At,
	}
	if err := s.RecordUsage(ctx, usage); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProviderCost(ctx, cost); err != nil {
		t.Fatal(err)
	}
	usage.At = usage.At.Add(time.Hour)
	cost.OccurredAt = usage.At
	if err := s.RecordUsage(ctx, usage); err == nil {
		t.Fatal("explicit measurement occurrence changed")
	}
	if err := s.RecordProviderCost(ctx, cost); err == nil {
		t.Fatal("explicit cost occurrence changed")
	}
}
