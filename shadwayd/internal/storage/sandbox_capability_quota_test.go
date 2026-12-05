package storage

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func sandboxQuotaDecision(snap EntitlementSnapshot) AdmitDecision {
	if !snap.Found || snap.Status != EntitlementActive || snap.PlanQuotaUnavailable {
		return AdmitDecision{ErrorCode: "temporarily_unavailable"}
	}
	if snap.PlanQuotaLimit != nil && snap.PlanQuotaUsed+snap.PlanQuotaOutstanding >= *snap.PlanQuotaLimit {
		return AdmitDecision{ErrorCode: "quota_exceeded"}
	}
	return AdmitDecision{Admit: true}
}

func TestSandboxActivationRejectsUnboundScheduledPlan(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("owner")
	if _, err := s.ActivateSandboxPlan(ctx, ids.New("missing-org"), owner); err == nil {
		t.Fatal("missing organization activated Sandbox")
	}
	org, _ := seedEffectTenant(t, s)
	if err := s.PublishStandardPlan(ctx, org, ids.New("plan"), billingplan.Developer, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateSandboxPlan(ctx, org, owner); err == nil || !strings.Contains(err.Error(), "scheduled plan") {
		t.Fatalf("unbound future plan activation err=%v", err)
	}
	var anchors int
	if err := s.pool.QueryRow(ctx, `select count(*) from billing_commands where kind='sandbox_activation' and request->>'owner_hash'=$1`, sandboxOwnerHash(owner)).Scan(&anchors); err != nil || anchors != 0 {
		t.Fatalf("rejected activations recorded %d owner anchors: %v", anchors, err)
	}
}

func TestSandboxSearchQuotaCountsHistoricalOwnerUsageWithoutPaidUsage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("owner")
	oldOrg, oldTask := seedEffectTenant(t, s)
	if _, err := s.ActivateSandboxPlan(ctx, oldOrg, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantEntitlement(ctx, oldOrg, "live", "research", "beta-standard", nil); err != nil {
		t.Fatal(err)
	}
	oldUsage := UsageRecord{MeasurementID: ids.New("usage"), OperationID: ids.New("op"),
		OrgID: oldOrg, Mode: "live", MandateID: oldTask, Capability: "research.deep_search",
		Meter: "deep_search_count", Unit: "count", Units: 1, At: time.Now().UTC()}
	if err := s.RecordUsage(ctx, oldUsage); err != nil {
		t.Fatal(err)
	}
	paidAt := time.Now().UTC().Add(time.Millisecond)
	if err := s.PublishStandardPlan(ctx, oldOrg, ids.New("plan"), billingplan.Developer, paidAt); err != nil {
		t.Fatal(err)
	}
	var inheritedHash *string
	var inheritedAnchor *time.Time
	if err := s.pool.QueryRow(ctx, `select sandbox_owner_hash,sandbox_activated_at from plan_entitlements where org_id=$1 and plan='developer'`, oldOrg).Scan(&inheritedHash, &inheritedAnchor); err != nil || inheritedHash == nil || inheritedAnchor == nil {
		t.Fatalf("paid plan lost Sandbox owner anchor: hash=%v anchor=%v err=%v", inheritedHash, inheritedAnchor, err)
	}
	// Paid usage after the effective boundary does not consume a Sandbox
	// capability quota, even though the owner binding survives the upgrade.
	paidUsage := oldUsage
	paidUsage.MeasurementID = ids.New("usage")
	paidUsage.OperationID = ids.New("op")
	paidUsage.At = paidAt.Add(time.Millisecond)
	if err := s.RecordUsage(ctx, paidUsage); err != nil {
		t.Fatal(err)
	}

	newOrg, newTask := seedEffectTenant(t, s)
	if _, err := s.ActivateSandboxPlan(ctx, newOrg, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantEntitlement(ctx, newOrg, "live", "research", "beta-standard", nil); err != nil {
		t.Fatal(err)
	}
	var used, outstanding int64
	intent, err := s.AdmitEffectIntent(ctx, AdmitRequest{
		OperationID: ids.New("op"), OrgID: newOrg, Mode: "live", TaskID: newTask,
		Capability: "research.deep_search", Action: "research.deep_search", Addon: "research",
		WindowStart: time.Now().UTC().Add(-time.Hour),
	}, func(snap EntitlementSnapshot) AdmitDecision {
		used, outstanding = snap.PlanQuotaUsed, snap.PlanQuotaOutstanding
		return sandboxQuotaDecision(snap)
	}, nil)
	if err != nil || intent.State != IntentClaimed || used != 1 || outstanding != 0 {
		t.Fatalf("historical Sandbox quota: state=%q used=%d outstanding=%d err=%v", intent.State, used, outstanding, err)
	}
}

func TestSandboxSearchQuotaSharedAcrossOwnerOrganizations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("owner")
	orgs := make([]string, 2)
	tasks := make([]string, 2)
	for i := range orgs {
		orgs[i], tasks[i] = seedEffectTenant(t, s)
		plan, err := s.ActivateSandboxPlan(ctx, orgs[i], owner)
		if err != nil || plan.SandboxActivatedAt == nil {
			t.Fatalf("activate sandbox org %d: %+v %v", i, plan, err)
		}
		if _, err := s.GrantEntitlement(ctx, orgs[i], "live", "research", "beta-standard", nil); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.GetPlanEntitlement(ctx, orgs[0])
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.GetPlanEntitlement(ctx, orgs[1])
	if err != nil || !first.SandboxActivatedAt.Equal(*second.SandboxActivatedAt) {
		t.Fatalf("owner anchor reset across organizations: first=%+v second=%+v err=%v", first, second, err)
	}

	const attempts = 11
	states := make([]string, attempts)
	errors := make([]error, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range states {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			orgIndex := i % len(orgs)
			intent, err := s.AdmitEffectIntent(ctx, AdmitRequest{
				OperationID: ids.New("op"), OrgID: orgs[orgIndex], Mode: "live", TaskID: tasks[orgIndex],
				Capability: "research.deep_search", Action: "research.deep_search", Addon: "research",
				WindowStart: time.Now().UTC().Add(-time.Hour),
			}, sandboxQuotaDecision, nil)
			states[i], errors[i] = intent.State, err
		}()
	}
	close(start)
	wg.Wait()
	claimed, denied := 0, 0
	for i, err := range errors {
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		switch states[i] {
		case IntentClaimed:
			claimed++
		case IntentAbandoned:
			denied++
		default:
			t.Fatalf("unexpected state %q", states[i])
		}
	}
	if claimed != 10 || denied != 1 {
		t.Fatalf("deep search admitted %d, denied %d; want 10 and 1", claimed, denied)
	}
}

func TestSandboxEmailDailyQuotaCountsSendsAndRepliesAcrossOrganizations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("owner")
	orgs := make([]string, 2)
	tasks := make([]string, 2)
	for i := range orgs {
		orgs[i], tasks[i] = seedEffectTenant(t, s)
		if _, err := s.ActivateSandboxPlan(ctx, orgs[i], owner); err != nil {
			t.Fatal(err)
		}
		for _, addon := range []string{"email", "mailbox"} {
			if _, err := s.GrantEntitlement(ctx, orgs[i], "live", addon, "beta-standard", nil); err != nil {
				t.Fatal(err)
			}
		}
	}

	const attempts = 26
	states := make([]string, attempts)
	errors := make([]error, attempts)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range states {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			orgIndex := i % len(orgs)
			action, addon := "email.send", "email"
			if i%2 == 1 {
				action, addon = "mailbox.reply", "mailbox"
			}
			intent, err := s.AdmitEffectIntent(ctx, AdmitRequest{
				OperationID: ids.New("op"), OrgID: orgs[orgIndex], Mode: "live", TaskID: tasks[orgIndex],
				Capability: action, Action: action, Addon: addon,
				WindowStart: time.Now().UTC().Add(-time.Hour),
			}, sandboxQuotaDecision, nil)
			states[i], errors[i] = intent.State, err
		}()
	}
	close(start)
	wg.Wait()
	claimed, denied := 0, 0
	for i, err := range errors {
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		switch states[i] {
		case IntentClaimed:
			claimed++
		case IntentAbandoned:
			denied++
		default:
			t.Fatalf("unexpected state %q", states[i])
		}
	}
	if claimed != 25 || denied != 1 {
		t.Fatalf("email admitted %d, denied %d; want 25 and 1", claimed, denied)
	}
}

func TestSumSandboxMetersPoolsOwnerOrganizations(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	owner := ids.New("owner")
	orgs := make([]string, 2)
	for i := range orgs {
		var task string
		orgs[i], task = seedEffectTenant(t, s)
		if _, err := s.ActivateSandboxPlan(ctx, orgs[i], owner); err != nil {
			t.Fatal(err)
		}
		for capability, meter := range map[string]string{"research.deep_search": "deep_search_count", "email.send": "email_sent_count"} {
			if err := s.RecordUsage(ctx, UsageRecord{MeasurementID: ids.New("usage"), OperationID: ids.New("op"),
				OrgID: orgs[i], Mode: "live", MandateID: task, Capability: capability,
				Meter: meter, Unit: "count", Units: 2, At: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Another owner's usage in the same window must not leak into the pool.
	stranger, strangerTask := seedEffectTenant(t, s)
	if _, err := s.ActivateSandboxPlan(ctx, stranger, ids.New("owner")); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUsage(ctx, UsageRecord{MeasurementID: ids.New("usage"), OperationID: ids.New("op"),
		OrgID: stranger, Mode: "live", MandateID: strangerTask, Capability: "research.deep_search",
		Meter: "deep_search_count", Unit: "count", Units: 5, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	plan, err := s.GetPlanEntitlement(ctx, orgs[0])
	if err != nil || plan.SandboxOwnerHash == nil || *plan.SandboxOwnerHash != sandboxOwnerHash(owner) {
		t.Fatalf("owner hash=%v err=%v", plan.SandboxOwnerHash, err)
	}
	now := time.Now().UTC()
	used, err := s.SumSandboxMeters(ctx, *plan.SandboxOwnerHash, now.Add(-time.Hour), now.Add(time.Hour), "deep_search_count", "email_sent_count", "sms_outbound_segments")
	if err != nil {
		t.Fatal(err)
	}
	if used["deep_search_count"] != 4 || used["email_sent_count"] != 4 || used["sms_outbound_segments"] != 0 || len(used) != 3 {
		t.Fatalf("used=%v, want 4/4/0", used)
	}
	later, err := s.SumSandboxMeters(ctx, *plan.SandboxOwnerHash, now.Add(time.Hour), now.Add(2*time.Hour), "deep_search_count")
	if err != nil || later["deep_search_count"] != 0 {
		t.Fatalf("out-of-window used=%v err=%v", later, err)
	}
}
