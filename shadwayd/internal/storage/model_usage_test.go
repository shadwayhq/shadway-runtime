package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

func modelUsageFixture(at time.Time) *shadway.InferenceUsage {
	uncached, read, write, five, hour := int64(10), int64(40), int64(20), int64(12), int64(8)
	return &shadway.InferenceUsage{
		MeteringVersion: 1, CompletedAt: &at, CredentialOwner: "shadway", UsageReported: true,
		Purpose: shadway.InferencePlanner, RequestedModel: "anthropic/model", Model: "model",
		InputTokens: 10, OutputTokens: 3, UncachedInputTokens: &uncached, CachedTokens: &read,
		CacheWriteTokens: &write, CacheWrite5mTokens: &five, CacheWrite1hTokens: &hour,
	}
}

func TestInferenceLedgerAtomicallyMetersCompletionAndReplays(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	task := mandate + ":task"
	seedTask(t, s, org, mandate, task, 1)
	// Switch the fixture into live mode so the outbox path runs as well.
	if _, err := s.pool.Exec(ctx, "update tasks set mode='live' where task_id=$1", task); err != nil {
		t.Fatal(err)
	}
	completed := time.Date(2026, time.August, 31, 23, 59, 59, 0, time.UTC)
	usage := modelUsageFixture(completed)
	event := agent.Event{ID: "inference:" + task, Kind: agent.EventInferenceCompleted, Inference: usage}
	recorder := NewRecorder(s, fixedClock{t: completed.Add(2 * time.Hour)})
	if err := recorder.Record(ctx, task, event); err != nil {
		t.Fatal(err)
	}
	recorder = NewRecorder(s, fixedClock{t: completed.Add(24 * time.Hour)})
	if err := recorder.Record(ctx, task, event); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var count, exported, writes int64
	var first, last time.Time
	err := s.pool.QueryRow(ctx, `select count(*), min(at), max(at),
  coalesce(sum(units) filter (where meter='model_cache_write_tokens'),0)
  from usage_records where mandate_id=$1`, mandate).Scan(&count, &first, &last, &writes)
	if err != nil {
		t.Fatal(err)
	}
	if count != 7 || writes != 20 || !first.Equal(completed) || !last.Equal(completed) {
		t.Fatalf("count=%d writes=%d occurrence=%v..%v", count, writes, first, last)
	}
	if err := s.pool.QueryRow(ctx, `select count(*) from billing_outbox b join usage_records u on u.operation_id=b.usage_id where u.mandate_id=$1`, mandate).Scan(&exported); err != nil {
		t.Fatal(err)
	}
	if exported != count {
		t.Fatalf("exports=%d measurements=%d", exported, count)
	}
	costs, err := s.SumProviderCostsSince(ctx, org, "live", completed.Add(-time.Second))
	if err != nil || len(costs) != 1 || costs[0].UnknownCount != 1 {
		t.Fatalf("costs=%+v err=%v", costs, err)
	}
	usage.OutputTokens++
	if err := recorder.Record(ctx, task, event); err == nil {
		t.Fatal("changed replay accepted")
	}
	actions, err := s.SumUsageByMandate(ctx, mandate)
	if err != nil || actions != 0 {
		t.Fatalf("model tokens counted as actions: %d %v", actions, err)
	}
}

func TestInferenceMeteringRollsBackWithCostFailure(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	task := mandate + ":task"
	seedTask(t, s, org, mandate, task, 1)
	usage := modelUsageFixture(time.Now().UTC())
	negative := int64(-1)
	usage.CostNanoUSD = &negative
	recorder := NewRecorder(s, fixedClock{t: time.Now().UTC()})
	if err := recorder.Record(ctx, task, agent.Event{ID: "inference:" + task, Kind: agent.EventInferenceCompleted, Inference: usage}); err == nil {
		t.Fatal("negative cost accepted")
	}
	var measurements, entries int64
	if err := s.pool.QueryRow(ctx, "select count(*) from usage_records where mandate_id=$1", mandate).Scan(&measurements); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, "select count(*) from ledger_entries where task_id=$1", task).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if measurements != 0 || entries != 0 {
		t.Fatalf("partial commit: measurements=%d ledger=%d", measurements, entries)
	}
}

func TestCustomerInferenceHasMeasurementsWithoutShadwayCost(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	task := mandate + ":task"
	seedTask(t, s, org, mandate, task, 1)
	usage := modelUsageFixture(time.Now().UTC())
	usage.CredentialOwner = "customer"
	if err := s.RecordInference(ctx, task, "call:"+task, "provider-request", usage); err != nil {
		t.Fatal(err)
	}
	var count, costs int64
	if err := s.pool.QueryRow(ctx, "select count(*) from usage_records where mandate_id=$1 and credential_owner='customer'", mandate).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, "select count(*) from provider_costs where org_id=$1", org).Scan(&costs); err != nil {
		t.Fatal(err)
	}
	if count != 7 || costs != 0 {
		t.Fatalf("measurements=%d Shadway costs=%d", count, costs)
	}
}

func TestHistoricalInferenceIsNotBackfilled(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, mandate := seedMandate(t, s)
	task := mandate + ":task"
	seedTask(t, s, org, mandate, task, 1)
	usage := modelUsageFixture(time.Now().UTC())
	usage.MeteringVersion = 0
	recorder := NewRecorder(s, fixedClock{t: time.Now().UTC()})
	event := agent.Event{ID: "inference:" + task, Kind: agent.EventInferenceCompleted, Inference: usage}
	if err := recorder.Record(ctx, task, event); err != nil {
		t.Fatal(err)
	}
	usage.MeteringVersion = 1
	if err := recorder.Record(ctx, task, event); err == nil {
		t.Fatal("historical entry was reclassified")
	}
	var count int64
	if err := s.pool.QueryRow(ctx, "select count(*) from usage_records where mandate_id=$1", mandate).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("historical usage backfilled: %d", count)
	}
}
