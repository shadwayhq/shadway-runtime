package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func TestProviderCostCorrectionResolvesUnknownWithoutRewriting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _ := seedMandate(t, s)
	at := time.Now().UTC().Add(-31 * 24 * time.Hour).Truncate(time.Microsecond)
	original := ProviderCost{ComponentID: ids.New("cost"), OperationID: ids.New("op"), OrgID: org, Mode: "live", Provider: "retell", Kind: "phone.call", Currency: "USD", OccurredAt: at, Unknown: true}
	if err := s.RecordProviderCost(ctx, original); err != nil {
		t.Fatal(err)
	}
	correction := original
	correction.ComponentID = ids.New("cost")
	correction.CorrectionOf = original.ComponentID
	correction.Unknown = false
	correction.AmountDecimal = "0.000000125"
	for range 2 {
		if err := s.RecordProviderCost(ctx, correction); err != nil {
			t.Fatal(err)
		}
	}
	totals, err := s.SumProviderCostsSince(ctx, org, "live", at.Add(-time.Second))
	if err != nil || len(totals) != 1 || totals[0].UnknownCount != 0 || totals[0].AmountDecimal != "0.000000125" {
		t.Fatalf("totals=%+v, %v", totals, err)
	}
	var known bool
	if err := s.pool.QueryRow(ctx, `select cost_known from provider_costs where operation_id=$1`, original.ComponentID).Scan(&known); err != nil || known {
		t.Fatalf("original evidence changed: %v, %v", known, err)
	}
	// A later adjustment is a signed delta, not a replacement total.
	adjustment := correction
	adjustment.ComponentID = ids.New("cost")
	adjustment.CorrectionOf = correction.ComponentID
	adjustment.AmountDecimal = "-0.000000025"
	if err := s.RecordProviderCost(ctx, adjustment); err != nil {
		t.Fatal(err)
	}
	totals, err = s.SumProviderCostsSince(ctx, org, "live", at.Add(-time.Second))
	if err != nil || len(totals) != 1 || totals[0].AmountDecimal != "0.000000100" {
		t.Fatalf("adjusted=%+v, %v", totals, err)
	}
	totals, err = s.SumProviderCostsSince(ctx, org, "live", at.Add(time.Hour))
	if err != nil || len(totals) != 0 {
		t.Fatalf("historical correction shifted into new period: %+v, %v", totals, err)
	}
}

func TestProviderCostCorrectionsCannotChangeAccountingScope(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _ := seedMandate(t, s)
	otherOrg, _ := seedMandate(t, s)
	original := ProviderCost{ComponentID: ids.New("cost"), OperationID: ids.New("op"), OrgID: org, Mode: "live", Provider: "retell", Kind: "phone.call", Currency: "USD", OccurredAt: time.Now().UTC().Truncate(time.Microsecond), AmountDecimal: "1.00"}
	if err := s.RecordProviderCost(ctx, original); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*ProviderCost)
	}{
		{name: "organization", mutate: func(c *ProviderCost) { c.OrgID = otherOrg }},
		{name: "mode", mutate: func(c *ProviderCost) { c.Mode = "test" }},
		{name: "currency", mutate: func(c *ProviderCost) { c.Currency = "EUR" }},
		{name: "provider", mutate: func(c *ProviderCost) { c.Provider = "other" }},
		{name: "service", mutate: func(c *ProviderCost) { c.Kind = "sms.send" }},
		{name: "occurrence", mutate: func(c *ProviderCost) { c.OccurredAt = c.OccurredAt.Add(30 * 24 * time.Hour) }},
		{name: "operation", mutate: func(c *ProviderCost) { c.OperationID = ids.New("op") }},
		{name: "self reference", mutate: func(c *ProviderCost) { c.CorrectionOf = c.ComponentID }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			correction := original
			correction.ComponentID = ids.New("cost")
			correction.CorrectionOf = original.ComponentID
			correction.AmountDecimal = "-0.01"
			tc.mutate(&correction)
			if err := s.RecordProviderCost(ctx, correction); err == nil {
				t.Fatal("correction changed accounting scope")
			}
		})
	}
}

func TestProviderCostCorrectionSupportsLegacyIdentity(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _ := seedMandate(t, s)
	original := ProviderCost{OperationID: ids.New("legacy"), OrgID: org, Mode: "live", Provider: "browser", Kind: "browser.run", Currency: "USD", OccurredAt: time.Now().UTC().Add(-31 * 24 * time.Hour).Truncate(time.Microsecond), AmountMicros: 1_000_000}
	if err := s.RecordProviderCost(ctx, original); err != nil {
		t.Fatal(err)
	}
	correction := original
	correction.ComponentID = ids.New("adjustment")
	correction.CorrectionOf = original.OperationID
	correction.AmountMicros = -900_000
	correction.AmountDecimal = "-0.90"
	if err := s.RecordProviderCost(ctx, correction); err != nil {
		t.Fatal(err)
	}
	totals, err := s.SumProviderCostsSince(ctx, org, "live", original.OccurredAt.Add(-time.Second))
	if err != nil || len(totals) != 1 || totals[0].AmountMicros != 100_000 {
		t.Fatalf("legacy correction=%+v, %v", totals, err)
	}
}

func TestNegativeProviderCostRequiresCorrection(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _ := seedMandate(t, s)
	cost := ProviderCost{OperationID: ids.New("cost"), OrgID: org, Mode: "live", Provider: "browser", Kind: "browser.run", Currency: "USD", OccurredAt: time.Now().UTC(), AmountDecimal: "-0.01"}
	if err := s.RecordProviderCost(ctx, cost); err == nil {
		t.Fatal("negative base decimal accepted")
	}
	cost.AmountDecimal = ""
	cost.AmountMicros = -1
	if err := s.RecordProviderCost(ctx, cost); err == nil {
		t.Fatal("negative base micros accepted")
	}
}
