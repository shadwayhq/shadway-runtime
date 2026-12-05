package admission

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func effectDocs() []PolicyDocument {
	return []PolicyDocument{{
		Layer: LayerPlatform,
		Rules: []PolicyRule{
			{ID: "org_phone_hourly", Plane: PlaneEffect, Resource: "phone.call", ScopeKind: ScopeOrg,
				Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(10), Period: time.Hour}},
			{ID: "acct_phone_concurrency", Plane: PlaneEffect, Resource: "phone.call", ScopeKind: ScopeProviderAccount,
				Capacity: &CapacityRule{Max: LimitOf(2)}},
		},
	}}
}

func effectReq() Request {
	return Request{
		OrgID: "org_acme", Mode: "test", Plane: PlaneEffect, Resource: "phone.call",
		Scopes: []Scope{
			{Kind: ScopeOrg, ID: "acme"},
			{Kind: ScopeProviderAccount, ID: "retell_shared"},
			{Kind: ScopeDestination, ID: "+15551234567"}, // no rule governs this scope
		},
		Now: time.Now(),
	}
}

// PlanEffect compiles a plan holding exactly the scopes a rule governs, carrying
// each rule's concrete rate and capacity, and the lease terms the caller states. A
// scope no rule mentions is dropped, so admission never consults an uncapped
// dimension.
func TestPlanEffectCompilesGovernedScopes(t *testing.T) {
	c := NewController(NewStaticProvider(effectDocs()), nil)

	plan, err := c.PlanEffect(context.Background(), effectReq(), LeaseSession, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Resource != "phone.call" || plan.Class != LeaseSession || plan.LeaseTTL != time.Hour {
		t.Fatalf("plan header = %+v, want phone.call/session/1h", plan)
	}
	if len(plan.Scopes) != 2 {
		t.Fatalf("scopes = %d, want 2 (org rate, account capacity); destination has no rule", len(plan.Scopes))
	}

	byRule := map[string]EffectScope{}
	for _, es := range plan.Scopes {
		byRule[es.RuleID] = es
	}
	rate, ok := byRule["org_phone_hourly"]
	if !ok || rate.Rate == nil || rate.Rate.Rate != 10 {
		t.Fatalf("org rate scope = %+v, want a rate of 10", rate)
	}
	cap, ok := byRule["acct_phone_concurrency"]
	if !ok || cap.Capacity == nil || cap.Capacity.Max != 2 {
		t.Fatalf("account capacity scope = %+v, want a capacity of 2", cap)
	}
}

// A plan for a resource no rule governs is empty, which makes admission
// behavior-preserving: it reduces to the entitlement-and-intent decision.
func TestPlanEffectEmptyForUngovernedResource(t *testing.T) {
	c := NewController(NewStaticProvider(effectDocs()), nil)
	req := effectReq()
	req.Resource = "email.send"

	plan, err := c.PlanEffect(context.Background(), req, LeaseRequest, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Scopes) != 0 {
		t.Fatalf("scopes = %d, want 0 for an ungoverned resource", len(plan.Scopes))
	}
}

// AsDefer recognizes an admission defer wrapped anywhere in an error chain and
// hands back its retry metadata, while a plain error is not mistaken for one.
func TestAsDeferUnwrapsChain(t *testing.T) {
	retry := time.Now().Add(time.Minute)
	wrapped := fmt.Errorf("claim effect: %w", &DeferError{
		RetryAt: retry, Code: CodeCapacityLimited, Rule: "acct_phone_concurrency",
		Scope: Scope{Kind: ScopeProviderAccount, ID: "retell_shared"},
	})

	d, ok := AsDefer(wrapped)
	if !ok {
		t.Fatal("AsDefer did not recognize a wrapped DeferError")
	}
	if !d.RetryAt.Equal(retry) || d.Code != CodeCapacityLimited {
		t.Fatalf("defer = %+v, want retry=%v code=%s", d, retry, CodeCapacityLimited)
	}

	if _, ok := AsDefer(errors.New("a real failure")); ok {
		t.Fatal("AsDefer mistook a plain error for a defer")
	}
}
