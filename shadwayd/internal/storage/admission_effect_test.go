package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// admitAll is the entitlement predicate for tests that isolate the platform rate
// and capacity logic: it always admits, so a verdict comes only from the plan's
// rate and capacity rules, not from an entitlement the test did not provision.
func admitAll(EntitlementSnapshot) AdmitDecision { return AdmitDecision{Admit: true} }

// effectReq builds a fresh admission request for one operation in the given tenant
// against the given clock, with a unique operation id so runs against the
// persistent dev database do not collide.
func effectReq(orgID, taskID string, now time.Time) AdmitRequest {
	return AdmitRequest{
		OperationID: ids.New("op"), OrgID: orgID, Mode: "test",
		TaskID: taskID, Capability: "phone.call", Action: "phone.call",
		WorkflowID: taskID, Now: now,
	}
}

// seedEffectTenant creates the org, mandate, and task an effect intent's foreign
// keys require, returning the org and task the requests bind to.
func seedEffectTenant(t *testing.T, s *Store) (orgID, taskID string) {
	t.Helper()
	orgID, mandateID := seedMandate(t, s)
	seedTask(t, s, orgID, mandateID, mandateID, 1)
	return orgID, mandateID
}

// defaultPlan is a plan compiled from the platform default policy (epoch 0), which
// the no-configured-policy epoch check treats as current.
func defaultPlan(scopes ...admission.EffectScope) admission.EffectPlan {
	return admission.EffectPlan{
		PolicyID: "polrev_platform_default", Epoch: 0, Resource: "phone.call",
		Scopes: scopes, Class: admission.LeaseSession, LeaseTTL: time.Hour,
	}
}

// With no platform rules, effect admission reduces to the entitlement-and-intent
// decision that predates the subsystem: an admitted effect gets a claimed intent,
// and a replay returns that same intent unchanged.
func TestAdmitEffectAllowWithNoPlatformRules(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	req := effectReq(orgID, taskID, time.Now().UTC())

	adm, err := s.AdmitEffect(ctx, req, defaultPlan(), admitAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adm.Verdict != admission.VerdictAllow {
		t.Fatalf("verdict = %s, want allow", adm.Verdict)
	}
	if adm.Intent.State != IntentClaimed {
		t.Fatalf("intent state = %q, want claimed", adm.Intent.State)
	}

	replay, err := s.AdmitEffect(ctx, req, defaultPlan(), admitAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Verdict != admission.VerdictAllow || replay.Intent.OperationID != adm.Intent.OperationID {
		t.Fatalf("replay = %s/%s, want the recorded allow for %s", replay.Verdict, replay.Intent.OperationID, req.OperationID)
	}
}

func TestAdmitEffectDeniesBlockedBillingAccount(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedEffectTenant(t, s)
	now := time.Now().UTC()
	if _, err := s.pool.Exec(ctx, `insert into billing_accounts(org_id, metronome_customer_id, contract_id, balance_cents) values($1, $2, 'contract', 0)`, orgID, ids.New("met")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"live", "test"} {
		if _, err := s.pool.Exec(ctx, `insert into entitlements(id, org_id, mode, addon) values($1, $2, $3, 'phone')`, ids.New("ent"), orgID, mode); err != nil {
			t.Fatal(err)
		}
	}
	var snapshot EntitlementSnapshot
	capture := func(snap EntitlementSnapshot) AdmitDecision { snapshot = snap; return AdmitDecision{Admit: true} }

	live := effectReq(orgID, "", now)
	live.Mode, live.Addon = "live", "phone"
	if _, err := s.AdmitEffect(ctx, live, defaultPlan(), capture, nil); err != nil {
		t.Fatal(err)
	}
	if !snapshot.BillingBlocked {
		t.Fatal("exhausted live account was not reported as blocked")
	}

	test := effectReq(orgID, "", now)
	test.Addon = "phone"
	if _, err := s.AdmitEffect(ctx, test, defaultPlan(), capture, nil); err != nil {
		t.Fatal(err)
	}
	if snapshot.BillingBlocked {
		t.Fatal("test mode must never be gated by the live balance")
	}

	if _, err := s.pool.Exec(ctx, `update billing_accounts set balance_cents = 250 where org_id = $1`, orgID); err != nil {
		t.Fatal(err)
	}
	funded := effectReq(orgID, "", now)
	funded.Mode, funded.Addon = "live", "phone"
	if _, err := s.AdmitEffect(ctx, funded, defaultPlan(), capture, nil); err != nil {
		t.Fatal(err)
	}
	if snapshot.BillingBlocked {
		t.Fatal("funded live account was reported as blocked")
	}
}

// A spent rate window defers the next arrival without charging it: two different
// operations arriving after the burst is gone both defer to the same retry time
// (neither consumed a token), leave no intent, and park in the waiter registry.
// When the clock reaches the retry time, a fresh operation is admitted.
func TestAdmitEffectRateDeferChargesNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	scope := uniqueScope()
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	// 1 per second, burst 1: one arrival admits, the next defers.
	rate := &admission.CompiledRate{Rate: 1, Period: time.Second, Burst: 1}
	plan := func() admission.EffectPlan {
		return defaultPlan(admission.EffectScope{RuleID: "rule_effect_rate", Scope: scope, Rate: rate})
	}

	first, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, now), plan(), admitAll, nil)
	if err != nil || first.Verdict != admission.VerdictAllow {
		t.Fatalf("first arrival: verdict=%s err=%v", first.Verdict, err)
	}

	// Two deferrals at the same instant must agree on the retry time: a defer that
	// charged a token would push the second one's retry later.
	reqA, reqB := effectReq(orgID, taskID, now), effectReq(orgID, taskID, now)
	deferA, err := s.AdmitEffect(ctx, reqA, plan(), admitAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	deferB, err := s.AdmitEffect(ctx, reqB, plan(), admitAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if deferA.Verdict != admission.VerdictDefer || deferB.Verdict != admission.VerdictDefer {
		t.Fatalf("verdicts = %s, %s, want both defer", deferA.Verdict, deferB.Verdict)
	}
	if !deferA.RetryAt.Equal(deferB.RetryAt) {
		t.Fatalf("retry times diverged (%v vs %v); a defer consumed a token", deferA.RetryAt, deferB.RetryAt)
	}
	if deferA.Code != admission.CodeRateLimited {
		t.Fatalf("defer code = %q, want %q", deferA.Code, admission.CodeRateLimited)
	}
	// A deferred operation records no intent and parks a wait.
	if _, err := s.GetEffectIntent(ctx, reqA.OperationID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deferred op has an intent (err=%v); a defer must write none", err)
	}
	waiters, err := s.WaitersForScope(ctx, "rule_effect_rate", scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiters) != 2 {
		t.Fatalf("waiters = %d, want 2 parked deferrals", len(waiters))
	}

	// At the advertised retry time a fresh operation is admitted again.
	admitted, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, deferA.RetryAt), plan(), admitAll, nil)
	if err != nil || admitted.Verdict != admission.VerdictAllow {
		t.Fatalf("arrival at retry time: verdict=%s err=%v", admitted.Verdict, err)
	}
}

// A rate rule set to zero is a hard block, not transient pressure: it denies with a
// recorded abandoned intent so the decision replays deterministically, and charges
// no rate token.
func TestAdmitEffectRateZeroDenies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	scope := uniqueScope()
	req := effectReq(orgID, taskID, time.Now().UTC())
	plan := defaultPlan(admission.EffectScope{
		RuleID: "rule_zero", Scope: scope,
		Rate: &admission.CompiledRate{Rate: 0, Period: time.Second, Burst: 0},
	})

	adm, err := s.AdmitEffect(ctx, req, plan, admitAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adm.Verdict != admission.VerdictDeny || adm.Code != admission.CodeRateLimited {
		t.Fatalf("verdict/code = %s/%q, want deny/%s", adm.Verdict, adm.Code, admission.CodeRateLimited)
	}
	if adm.Intent.State != IntentAbandoned {
		t.Fatalf("intent state = %q, want abandoned", adm.Intent.State)
	}
}

// Deny wins over Defer: an entitlement that refuses turns a would-be rate deferral
// into a terminal denial, so a run never parks on a window a ceiling would refuse
// anyway.
func TestAdmitEffectEntitlementDenyBeatsRateDefer(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	scope := uniqueScope()
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	rate := &admission.CompiledRate{Rate: 1, Period: time.Second, Burst: 1}
	plan := func() admission.EffectPlan {
		return defaultPlan(admission.EffectScope{RuleID: "rule_precedence", Scope: scope, Rate: rate})
	}
	denyEnt := func(EntitlementSnapshot) AdmitDecision {
		return AdmitDecision{Admit: false, ErrorCode: "limit_exceeded"}
	}

	// Spend the burst so the rate alone would defer.
	if first, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, now), plan(), admitAll, nil); err != nil || first.Verdict != admission.VerdictAllow {
		t.Fatalf("seed arrival: verdict=%s err=%v", first.Verdict, err)
	}
	adm, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, now), plan(), denyEnt, nil)
	if err != nil {
		t.Fatal(err)
	}
	if adm.Verdict != admission.VerdictDeny || adm.Code != "limit_exceeded" {
		t.Fatalf("verdict/code = %s/%q, want deny/limit_exceeded", adm.Verdict, adm.Code)
	}
}

// The strict semaphore at the effect layer: capacity of one, many concurrent
// admissions of distinct operations, exactly one Allow and the rest Defer. This is
// the case a count-under-cap read would over-admit.
func TestAdmitEffectCapacityStrictSemaphore(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	scope := uniqueScope()
	now := time.Now().UTC()
	plan := func() admission.EffectPlan {
		return defaultPlan(admission.EffectScope{
			RuleID: "rule_effect_cap", Scope: scope,
			Capacity: &admission.CompiledCapacity{Max: 1},
		})
	}

	const workers = 24
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		allowed  int
		deferred int
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			adm, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, now), plan(), admitAll, nil)
			if err != nil {
				t.Errorf("admit: %v", err)
				return
			}
			mu.Lock()
			switch adm.Verdict {
			case admission.VerdictAllow:
				allowed++
			case admission.VerdictDefer:
				deferred++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	if allowed != 1 {
		t.Fatalf("allowed = %d against a capacity of 1, want exactly 1", allowed)
	}
	if deferred != workers-1 {
		t.Fatalf("deferred = %d, want %d", deferred, workers-1)
	}
}

// AdmitOperationEffect is the operation-internal effect gate: it charges nothing on
// a Defer, and a replay of the same not-yet-claimed effect (same operation and
// index) returns Allow from its reservation without re-charging.
func TestAdmitOperationEffectDeferThenReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)
	rate := &admission.CompiledRate{Rate: 1, Period: time.Second, Burst: 1}
	plan := admission.EffectPlan{
		PolicyID: "polrev_platform_default", Resource: "browser.run", Class: admission.LeaseRequest,
		LeaseTTL: time.Hour,
		Scopes:   []admission.EffectScope{{RuleID: "op_rate", Scope: scope, Rate: rate}},
	}
	opID := ids.New("op")
	req := func(idx int64) OperationEffectAdmitRequest {
		return OperationEffectAdmitRequest{
			OperationID: opID, EffectIndex: idx, OrgID: "org_acme", Mode: "test",
			WorkflowID: opID, Now: now,
		}
	}

	// Effect 0 admits and spends the burst.
	if adm, err := s.AdmitOperationEffect(ctx, req(0), plan); err != nil || adm.Verdict != admission.VerdictAllow {
		t.Fatalf("effect 0: verdict=%s err=%v", adm.Verdict, err)
	}
	// A replay of effect 0 (not yet claimed) returns Allow from its reservation.
	if adm, err := s.AdmitOperationEffect(ctx, req(0), plan); err != nil || adm.Verdict != admission.VerdictAllow {
		t.Fatalf("effect 0 replay: verdict=%s err=%v", adm.Verdict, err)
	}
	// Effect 1 at the same instant is over the spent window: it defers, charging
	// nothing, and parks a wait keyed by its holder.
	adm, err := s.AdmitOperationEffect(ctx, req(1), plan)
	if err != nil {
		t.Fatal(err)
	}
	if adm.Verdict != admission.VerdictDefer || adm.Code != admission.CodeRateLimited {
		t.Fatalf("effect 1: verdict/code = %s/%q, want defer/%s", adm.Verdict, adm.Code, admission.CodeRateLimited)
	}
	waiters, err := s.WaitersForScope(ctx, "op_rate", scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiters) != 1 || waiters[0].WorkflowID != opID {
		t.Fatalf("waiters = %+v, want one for %s", waiters, opID)
	}
}

// A plan compiled from a superseded epoch is refused inside the transaction, so an
// urgent limit change binds immediately rather than waiting out a cache TTL. With
// no configured policy the platform default (epoch 0) is current; any other epoch
// is stale.
func TestAdmitEffectStalePolicyRefused(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID := seedEffectTenant(t, s)
	stale := defaultPlan()
	stale.Epoch = 99

	_, err := s.AdmitEffect(ctx, effectReq(orgID, taskID, time.Now().UTC()), stale, admitAll, nil)
	if !errors.Is(err, ErrStalePolicy) {
		t.Fatalf("err = %v, want ErrStalePolicy", err)
	}
}
