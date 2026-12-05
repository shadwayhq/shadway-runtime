package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func TestPhoneCompletionRecordsNativeUsageAndUnknownCostOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	seedTask(t, s, org, mandate, mandate, 1)
	opID := "exec:" + mandate + ":0:0"
	call, op, inserted, err := s.ClaimPhoneCallWithOperation(ctx, NewPhoneCall{
		OperationID: opID, OrgID: org, Mode: "live", TaskID: mandate,
		Action: "phone.call", Direction: "outbound", FromNumber: "+13025550107",
		ToNumber: "+13025550999",
	}, mandate, nil, 1)
	if err != nil || !inserted {
		t.Fatalf("claim: inserted=%v err=%v", inserted, err)
	}
	callID := ids.New("call")
	call, err = s.AdvancePhoneCall(ctx, opID, PhoneCallUpdate{Status: CallEnded, ProviderCallID: callID})
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(2026, 8, 20, 12, 1, 0, 123000000, time.UTC)
	completion := PhoneCompletion{
		StartTimestampMillis: end.Add(-time.Minute).UnixMilli(),
		EndTimestampMillis:   end.UnixMilli(), DurationMillis: 60000,
	}
	for range 2 {
		if err := s.RecordPhoneCompletion(ctx, call, op, completion); err != nil {
			t.Fatal(err)
		}
	}
	var quantity, records, exports int64
	var at, start time.Time
	if err := s.pool.QueryRow(ctx, `select units, at, interval_start from usage_records
where operation_id=$1`, "phone:"+callID+":connected").Scan(&quantity, &at, &start); err != nil {
		t.Fatal(err)
	}
	if quantity != 60000 || !at.Equal(end) || !start.Equal(end.Add(-time.Minute)) {
		t.Fatalf("measurement = %d %s %s", quantity, start, at)
	}
	if err := s.pool.QueryRow(ctx, `select count(*) from usage_records where source_operation_id=$1`, opID).Scan(&records); err != nil || records != 1 {
		t.Fatalf("measurements = %d, %v", records, err)
	}
	if err := s.pool.QueryRow(ctx, `select count(*) from billing_outbox where usage_id=$1`, "phone:"+callID+":connected").Scan(&exports); err != nil || exports != 1 {
		t.Fatalf("exports = %d, %v", exports, err)
	}
	var known bool
	if err := s.pool.QueryRow(ctx, `select cost_known from provider_costs where operation_id=$1`, "phone:"+callID+":retell").Scan(&known); err != nil || known {
		t.Fatalf("provider cost known=%v err=%v", known, err)
	}
	cost := "3.4466"
	completion.CostCents = &cost
	for range 2 {
		if err := s.RecordPhoneCompletion(ctx, call, op, completion); err != nil {
			t.Fatal(err)
		}
	}
	var amount string
	if err := s.pool.QueryRow(ctx, `select amount_decimal::text from provider_costs where operation_id=$1`, "phone:"+callID+":retell:final").Scan(&amount); err != nil || amount != "0.034466" {
		t.Fatalf("final cost=%q err=%v", amount, err)
	}
	if err := s.pool.QueryRow(ctx, `select count(*) from provider_costs where source_operation_id=$1`, opID).Scan(&records); err != nil || records != 2 {
		t.Fatalf("cost components=%d err=%v", records, err)
	}
	totals, err := s.SumProviderCostsSince(ctx, org, "live", end.Add(-time.Hour))
	if err != nil || len(totals) != 1 || totals[0].AmountDecimal != "0.034466" || totals[0].UnknownCount != 0 {
		t.Fatalf("bundled cost totals=%+v err=%v", totals, err)
	}
	completion.DurationMillis++
	if err := s.RecordPhoneCompletion(ctx, call, op, completion); err == nil {
		t.Fatal("changed final duration reused an immutable identity")
	}
}

func TestCentsToUSD(t *testing.T) {
	cases := []struct {
		cents string
		want  string
	}{
		{cents: "0", want: "0"},
		{cents: "3.4466", want: "0.034466"},
		{cents: "100", want: "1"},
		{cents: "0.0000000125", want: "0.000000000125"},
		{cents: "-1"},
		{cents: "1e2"},
	}
	for _, tc := range cases {
		t.Run(tc.cents, func(t *testing.T) {
			got, err := centsToUSD(tc.cents)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted invalid cost %q", tc.cents)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("cost=%q err=%v, want %q", got, err, tc.want)
			}
		})
	}
}
