package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWorkspaceLimitsRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _ := seedMandate(t, s)
	if _, err := s.WorkspaceLimits(ctx, org); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unset limits: %v", err)
	}
	task, month := int64(5000), int64(20000)
	actions := int32(40)
	if _, err := s.PutWorkspaceLimits(ctx, org, "human", WorkspaceLimits{
		Currency: "usd", TaskSpendMaximum: &task, MonthlySpendMaximum: &month, TaskActionMaximum: &actions,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.WorkspaceLimits(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if got.Currency != "usd" || *got.TaskSpendMaximum != task ||
		*got.MonthlySpendMaximum != month || *got.TaskActionMaximum != actions || got.UpdatedAt.IsZero() {
		t.Fatalf("limits = %+v", got)
	}

	// Clearing every limit must store nulls, not keep the old values.
	if _, err := s.PutWorkspaceLimits(ctx, org, "human", WorkspaceLimits{Currency: "eur"}); err != nil {
		t.Fatal(err)
	}
	got, err = s.WorkspaceLimits(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if got.Currency != "eur" || got.TaskSpendMaximum != nil ||
		got.MonthlySpendMaximum != nil || got.TaskActionMaximum != nil {
		t.Fatalf("cleared limits = %+v", got)
	}

	if _, err := s.PutWorkspaceLimits(ctx, org, "human", WorkspaceLimits{Currency: "usd", TaskSpendMaximum: &month, MonthlySpendMaximum: &task}); err == nil {
		t.Fatal("the table accepted task_spend_maximum above monthly_spend_maximum")
	}
}

// spendFixture seeds a running operation whose mandate may spend up to 1000
// minor units of currency, and returns it with its loop fence.
func spendFixture(t *testing.T, s *Store, currency string) (orgID, mandateID string, op Operation, fence OpFence) {
	t.Helper()
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	if _, err := s.pool.Exec(ctx,
		`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		 select id, 1, org_id, mode, jsonb_build_object('spend', jsonb_build_object('maximum', jsonb_build_object('amount', 1000, 'currency', $2::text))), '{}', created_by
		 from mandates where id = $1`, mandateID, currency); err != nil {
		t.Fatalf("seed authority: %v", err)
	}
	op, _ = claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 1000)
	fence = OpFence{Token: leaseToken(t, s, op.ID)}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("to running: %v", err)
	}
	return orgID, mandateID, op, fence
}

// resolveEffect walks a claimed effect through dispatch to a resolution.
func resolveEffect(t *testing.T, s *Store, opID string, fence OpFence, index int, resolution string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.MarkOperationEffectDispatching(ctx, opID, fence, index, time.Now()); err != nil {
		t.Fatalf("dispatching: %v", err)
	}
	if _, _, err := s.SettleOperationEffect(ctx, opID, fence, EffectSettle{EffectIndex: index, Status: EffectExecuted, MarkExecuted: true}); err != nil {
		t.Fatalf("executed: %v", err)
	}
	if _, _, err := s.SettleOperationEffect(ctx, opID, fence, EffectSettle{EffectIndex: index, Status: EffectResolved, Resolution: resolution}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
}

func putMonthlyMaximum(t *testing.T, s *Store, orgID, currency string, maximum int64) {
	t.Helper()
	if _, err := s.PutWorkspaceLimits(context.Background(), orgID, "human", WorkspaceLimits{Currency: currency, MonthlySpendMaximum: &maximum}); err != nil {
		t.Fatal(err)
	}
}

func monthSpend(t *testing.T, s *Store, orgID string, at time.Time) int64 {
	t.Helper()
	spend, err := s.OrgMonthSpend(context.Background(), orgID, "test", at, "usd")
	if err != nil {
		t.Fatal(err)
	}
	return spend
}

// TestOrgMonthSpendLimit proves the monthly limit refuses a reservation that
// would overrun it, hands back the mandate reservation it made first, and that
// settling moves the workspace counter the same way it moves the mandate's.
func TestOrgMonthSpendLimit(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, op, fence := spendFixture(t, s, "usd")
	putMonthlyMaximum(t, s, orgID, "usd", 150)
	now := time.Now()

	_, first, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{Kind: "purchase", AmountMinor: 100, Status: EffectAuthorized})
	if err != nil || !ok {
		t.Fatalf("first claim: ok=%v err=%v", ok, err)
	}
	var heldMonth time.Time
	var heldCurrency string
	if err := s.pool.QueryRow(ctx, `select spend_month, spend_currency from operation_effects where operation_id = $1 and effect_index = $2`,
		op.ID, first.EffectIndex).Scan(&heldMonth, &heldCurrency); err != nil {
		t.Fatal(err)
	}
	if !heldMonth.Equal(MonthStart(now)) || heldCurrency != "usd" {
		t.Fatalf("hold = %v %s, want %v usd", heldMonth, heldCurrency, MonthStart(now))
	}
	if got := monthSpend(t, s, orgID, now); got != 100 {
		t.Fatalf("month spend = %d, want 100", got)
	}

	// The mandate has room for 80 more; the workspace month does not.
	_, refused, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{Kind: "purchase", AmountMinor: 80, Status: EffectAuthorized})
	if err != nil || ok || refused.GuardReason != SpendDeniedWorkspace {
		t.Fatalf("over-limit claim: ok=%v reason=%q err=%v", ok, refused.GuardReason, err)
	}
	usage, err := s.GetMandateUsage(ctx, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if usage.ReservedMinor != 100 {
		t.Fatalf("mandate reserved = %d, want 100: the refused claim kept its mandate reservation", usage.ReservedMinor)
	}

	// Releasing the first effect frees the month for a larger one.
	resolveEffect(t, s, op.ID, fence, first.EffectIndex, ResolutionNotApplied)
	if got := monthSpend(t, s, orgID, now); got != 0 {
		t.Fatalf("month spend after release = %d, want 0", got)
	}
	_, second, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{Kind: "purchase", AmountMinor: 120, Status: EffectAuthorized})
	if err != nil || !ok {
		t.Fatalf("second claim: ok=%v err=%v", ok, err)
	}
	resolveEffect(t, s, op.ID, fence, second.EffectIndex, ResolutionApplied)
	var reserved, committed int64
	if err := s.pool.QueryRow(ctx, `select reserved_minor, committed_minor from org_month_spend where org_id = $1 and mode = 'test'`, orgID).Scan(&reserved, &committed); err != nil {
		t.Fatal(err)
	}
	if reserved != 0 || committed != 120 {
		t.Fatalf("org month = reserved %d committed %d, want 0 and 120", reserved, committed)
	}

	// A commitment the month can't cover is denied with the workspace reason.
	eff, _, err := s.RecordCommitEffect(ctx, op.ID, fence, CommitClaim{
		Kind: "purchase", AmountMinor: 50, Status: EffectAuthorized, GuardVerdict: "allow", Reserve: true, IdempotencyKey: "call-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if eff.Status != EffectDenied || eff.GuardReason != SpendDeniedWorkspace {
		t.Fatalf("commit effect = %s %s, want denied %s", eff.Status, eff.GuardReason, SpendDeniedWorkspace)
	}
}

// TestOrgMonthSpendSettlesInReservedMonth proves a reservation made last month
// is released from last month's row, not the current one.
func TestOrgMonthSpendSettlesInReservedMonth(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _, op, fence := spendFixture(t, s, "usd")
	_, eff, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{Kind: "purchase", AmountMinor: 100, Status: EffectAuthorized})
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	// Move the reservation into the previous month, as if it had been claimed there.
	now := time.Now()
	last := MonthStart(MonthStart(now).Add(-time.Hour))
	if _, err := s.pool.Exec(ctx, `update org_month_spend set month = $2 where org_id = $1`, orgID, last); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update operation_effects set spend_month = $3 where operation_id = $1 and effect_index = $2`, op.ID, eff.EffectIndex, last); err != nil {
		t.Fatal(err)
	}
	resolveEffect(t, s, op.ID, fence, eff.EffectIndex, ResolutionApplied)
	if got := monthSpend(t, s, orgID, last); got != 100 {
		t.Fatalf("last month spend = %d, want 100 committed", got)
	}
	if got := monthSpend(t, s, orgID, now); got != 0 {
		t.Fatalf("this month spend = %d, want 0", got)
	}
}

// TestOrgMonthSpendIgnoresOtherCurrencies proves a limit in one currency
// neither limits nor counts spend in another.
func TestOrgMonthSpendIgnoresOtherCurrencies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _, op, fence := spendFixture(t, s, "eur")
	putMonthlyMaximum(t, s, orgID, "usd", 10)
	if _, _, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{Kind: "purchase", AmountMinor: 500, Status: EffectAuthorized}); err != nil || !ok {
		t.Fatalf("eur claim under a usd limit: ok=%v err=%v", ok, err)
	}
	if got := monthSpend(t, s, orgID, time.Now()); got != 0 {
		t.Fatalf("usd month spend = %d, want 0", got)
	}
	eur, err := s.OrgMonthSpend(ctx, orgID, "test", time.Now(), "eur")
	if err != nil {
		t.Fatal(err)
	}
	if eur != 500 {
		t.Fatalf("eur month spend = %d, want 500", eur)
	}
}
