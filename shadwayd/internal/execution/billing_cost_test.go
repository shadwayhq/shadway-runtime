package execution_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func TestExecutePreservesExactCostOnFailure(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	org, task := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, org, 10)
	nanos := int64(125)
	proxy := newScriptedProxy(channel.ExecuteOutcome{Result: shadway.Result{Err: "business_failed", CostNanoUSD: &nanos}})
	executor := newExecutor(t, s, proxy, clk)
	request := sendRequest(org, task, ids.New("mr"), 0)
	for range 2 {
		if _, err := executor.Execute(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.SumProviderCostsSince(ctx, org, "test", clk.Now().Add(-time.Second))
	if err != nil || len(rows) != 1 {
		t.Fatalf("costs=%+v err=%v", rows, err)
	}
	if rows[0].AmountDecimal != "0.000000125" {
		t.Fatalf("exact cost=%s", rows[0].AmountDecimal)
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches=%d", proxy.dispatches)
	}
}

func TestBookkeepingRetryPreservesDispatchPeriod(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	org, task := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, org, 10)
	nanos := int64(125)
	proxy := newScriptedProxy(channel.ExecuteOutcome{Result: shadway.Result{OK: true, CostNanoUSD: &nanos}})
	request := sendRequest(org, task, ids.New("mr"), 0)
	first := newExecutor(t, s, proxy, clk)
	if _, err := first.Execute(ctx, request); err != nil {
		t.Fatal(err)
	}
	// Recreate the crash state after usage/cost commit but before intent settlement.
	if _, err := pool.Exec(ctx, `update effect_intents set state='executed' where operation_id=$1`, request.IdempotencyKey); err != nil {
		t.Fatal(err)
	}
	later := fixedClock{t: clk.Now().Add(31 * 24 * time.Hour)}
	retry := newExecutor(t, s, proxy, later)
	if _, err := retry.Execute(ctx, request); err != nil {
		t.Fatal(err)
	}
	var usageAt, costAt, dispatchAt time.Time
	if err := pool.QueryRow(ctx, `select u.at,c.occurred_at,i.dispatched_at from usage_records u join provider_costs c on c.operation_id=u.operation_id join effect_intents i on i.operation_id=u.operation_id where u.operation_id=$1`, request.IdempotencyKey).Scan(&usageAt, &costAt, &dispatchAt); err != nil {
		t.Fatal(err)
	}
	if !usageAt.Equal(clk.Now()) || !costAt.Equal(clk.Now()) || !dispatchAt.Equal(clk.Now()) {
		t.Fatalf("occurrence shifted: usage %v, cost %v, dispatch %v", usageAt, costAt, dispatchAt)
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches=%d", proxy.dispatches)
	}
	if _, err := pool.Exec(ctx, `update effect_intents set dispatched_at=now() where operation_id=$1`, request.IdempotencyKey); err == nil {
		t.Fatal("dispatch time was mutable")
	}
}

func TestSMSSegmentsAndCostSurviveReplay(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	org, task := seedRunnableMandate(t, s, pool)
	quota := int64(10)
	if _, err := s.GrantEntitlement(ctx, org, "test", "sms", "beta-standard", &quota); err != nil {
		t.Fatal(err)
	}
	cost := int64(5_100_001)
	proxy := newScriptedProxy(channel.ExecuteOutcome{Result: shadway.Result{OK: true,
		Proof: "sms://message/m1", Output: map[string]any{"message_id": "m1", "segments": int64(2)},
		CostNanoUSD: &cost}})
	executor := newExecutor(t, s, proxy, clk)
	request := sendRequest(org, task, ids.New("mr"), 0)
	request.Capability = "sms"
	request.Action = shadway.Action{Name: "sms.send", Effect: shadway.EffectWrite,
		Params: map[string]any{"to": "+14155552671", "body": "hello"}}
	for range 2 {
		if _, err := executor.Execute(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	var segments int64
	if err := pool.QueryRow(ctx, `select coalesce(sum(units),0) from usage_records where source_operation_id=$1 and meter='sms_outbound_segments'`, request.IdempotencyKey).Scan(&segments); err != nil || segments != 2 {
		t.Fatalf("SMS segments=%d err=%v", segments, err)
	}
	rows, err := s.SumProviderCostsSince(ctx, org, "test", clk.Now().Add(-time.Second))
	if err != nil || len(rows) != 1 || rows[0].AmountDecimal != "0.005100001" {
		t.Fatalf("SMS costs=%+v err=%v", rows, err)
	}
	actions, err := s.SumUsageByMandate(ctx, task)
	if err != nil || actions != 1 || proxy.dispatches != 1 {
		t.Fatalf("SMS replay actions=%d dispatches=%d err=%v", actions, proxy.dispatches, err)
	}
}

func TestNativeMeasurementsPreserveActionQuotasAndUnknownCosts(t *testing.T) {
	cases := []struct {
		name        string
		action      string
		result      shadway.Result
		meter       string
		capability  string
		wantActions int64
	}{
		{name: "accepted email", capability: "email", action: "email.send", result: shadway.Result{OK: true, Proof: "email://message/accepted"}, meter: "email_sent_count", wantActions: 1},
		{name: "search with no useful hits", capability: "research", action: "research.search", result: shadway.Result{OK: true, Proof: "research://search"}, meter: "standard_search_count", wantActions: 1},
		{name: "deep search", capability: "research", action: "research.deep_search", result: shadway.Result{OK: true, Proof: "research://deep_search"}, meter: "deep_search_count", wantActions: 1},
		{name: "failed content retrieval", capability: "research", action: "research.read", result: shadway.Result{Err: "read_failed", Proof: "research://read"}, meter: "research_retrieval_count"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, pool, clk := execFixture(t)
			ctx := context.Background()
			org, task := seedRunnableMandate(t, s, pool)
			quota := int64(10)
			if _, err := s.GrantEntitlement(ctx, org, "test", tc.capability, "beta-standard", &quota); err != nil {
				t.Fatal(err)
			}
			proxy := newScriptedProxy(channel.ExecuteOutcome{Result: tc.result})
			executor := newExecutor(t, s, proxy, clk)
			req := sendRequest(org, task, "", 0)
			req.Capability = tc.capability
			req.CredentialRef = ""
			req.Action = shadway.Action{Name: tc.action, Effect: shadway.EffectRead}
			if tc.capability == "email" {
				req = sendRequest(org, task, ids.New("mr"), 0)
			}
			for range 2 {
				if _, err := executor.Execute(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			var native int64
			if err := pool.QueryRow(ctx, `select coalesce(sum(units),0) from usage_records where source_operation_id=$1 and meter=$2`, req.IdempotencyKey, tc.meter).Scan(&native); err != nil || native != 1 {
				t.Fatalf("native quantity=%d, %v", native, err)
			}
			actions, err := s.SumUsageByMandate(ctx, task)
			if err != nil || actions != tc.wantActions {
				t.Fatalf("action quota changed: %d, %v", actions, err)
			}
			var known bool
			if err := pool.QueryRow(ctx, `select cost_known from provider_costs where operation_id=$1`, req.IdempotencyKey).Scan(&known); err != nil || known {
				t.Fatalf("unknown cost silently zeroed: %v, %v", known, err)
			}
			if proxy.dispatches != 1 {
				t.Fatal("replay dispatched again")
			}
		})
	}
}
