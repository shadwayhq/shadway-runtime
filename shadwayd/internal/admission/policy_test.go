package admission

import (
	"testing"
	"time"
)

// narrow is the safety property of the whole hierarchy: an inner layer may tighten
// an outer ceiling but never raise past it. Every row asserts that composing two
// limits yields the more restrictive real cap.
func TestNarrowNeverRaisesPastCeiling(t *testing.T) {
	cases := []struct {
		name  string
		outer Limit
		inner Limit
		want  Limit
	}{
		{"inner inherit keeps outer", LimitOf(10), InheritLimit(), LimitOf(10)},
		{"inner unlimited cannot raise", LimitOf(10), UnlimitedLimit(), LimitOf(10)},
		{"inner lower tightens", LimitOf(10), LimitOf(4), LimitOf(4)},
		{"inner higher is clamped to outer", LimitOf(10), LimitOf(40), LimitOf(10)},
		{"inner zero forbids all", LimitOf(10), LimitOf(0), LimitOf(0)},
		{"outer unlimited yields inner cap", UnlimitedLimit(), LimitOf(7), LimitOf(7)},
		{"both unlimited stays uncapped", UnlimitedLimit(), UnlimitedLimit(), UnlimitedLimit()},
		{"outer inherit yields inner cap", InheritLimit(), LimitOf(3), LimitOf(3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := narrow(tc.outer, tc.inner)
			if got != tc.want {
				t.Errorf("narrow(%+v, %+v) = %+v, want %+v", tc.outer, tc.inner, got, tc.want)
			}
		})
	}
}

// Value must keep a concrete zero distinct from an absent limit: zero is a real
// "allow none", not "no opinion".
func TestLimitValueDistinguishesZeroFromAbsent(t *testing.T) {
	if v, ok := LimitOf(0).Value(); !ok || v != 0 {
		t.Errorf("LimitOf(0).Value() = (%d, %v), want (0, true)", v, ok)
	}
	if _, ok := InheritLimit().Value(); ok {
		t.Error("InheritLimit().Value() reported a concrete value")
	}
	if _, ok := UnlimitedLimit().Value(); ok {
		t.Error("UnlimitedLimit().Value() reported a concrete value")
	}
}

func rateRule(id string, layer Layer, rate int64) PolicyDocument {
	return PolicyDocument{Layer: layer, Rules: []PolicyRule{{
		ID: id, Plane: PlaneEdge, Resource: "api", ScopeKind: ScopeOrg,
		Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(rate), Period: time.Minute},
	}}}
}

// The compiled policy is the intersection of the layers: the tenant's own value
// binds when it is the tightest, but it can never widen its allocation, which can
// never widen the platform envelope.
func TestCompileIntersectsLayersWithCeilings(t *testing.T) {
	pol := compile("polrev_1", 7, []PolicyDocument{
		rateRule("plat_api", LayerPlatform, 100),
		rateRule("alloc_api", LayerAllocation, 50),
		rateRule("cust_api", LayerCustomer, 20),
	})
	r, ok := pol.Rule(PlaneEdge, "api", ScopeOrg)
	if !ok {
		t.Fatal("expected a compiled rule for edge/api/org")
	}
	if r.Rate == nil || r.Rate.Rate != 20 {
		t.Fatalf("effective rate = %+v, want 20 (tightest layer)", r.Rate)
	}
	if r.ID != "cust_api" {
		t.Errorf("rule id = %q, want the tenant-facing cust_api", r.ID)
	}

	// A customer trying to raise past its allocation is clamped to the allocation.
	pol = compile("polrev_2", 8, []PolicyDocument{
		rateRule("plat_api", LayerPlatform, 100),
		rateRule("alloc_api", LayerAllocation, 50),
		rateRule("cust_api", LayerCustomer, 90),
	})
	r, _ = pol.Rule(PlaneEdge, "api", ScopeOrg)
	if r.Rate.Rate != 50 {
		t.Errorf("effective rate = %d, want 50 (customer cannot raise past allocation)", r.Rate.Rate)
	}
}

// A dimension no layer caps compiles to nothing, so admission skips it entirely.
func TestCompileOmitsUncappedDimensions(t *testing.T) {
	pol := compile("polrev_3", 1, []PolicyDocument{{
		Layer: LayerPlatform,
		Rules: []PolicyRule{{
			ID: "plat_api", Plane: PlaneEdge, Resource: "api", ScopeKind: ScopeOrg,
			Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: UnlimitedLimit(), Period: time.Minute},
		}},
	}})
	if _, ok := pol.Rule(PlaneEdge, "api", ScopeOrg); ok {
		t.Error("an unlimited-only dimension should compile to no rule")
	}
}

// A wildcard-resource rule governs every resource its plane and scope kind admit
// that no exact rule names, so one platform default can cap every model or action
// family without listing them. An exact rule still wins over the wildcard.
func TestRuleFallsBackToWildcardResource(t *testing.T) {
	pol := compile("polrev_wild", 1, []PolicyDocument{{
		Layer: LayerPlatform,
		Rules: []PolicyRule{
			{
				ID: "compute_org", Plane: PlaneCompute, Resource: ResourceAny, ScopeKind: ScopeOrg,
				Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(600), Period: time.Minute},
			},
			{
				ID: "compute_org_slow_model", Plane: PlaneCompute, Resource: "anthropic/opus", ScopeKind: ScopeOrg,
				Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(60), Period: time.Minute},
			},
		},
	}})

	// An unnamed model resolves through the wildcard.
	r, ok := pol.Rule(PlaneCompute, "anthropic/haiku", ScopeOrg)
	if !ok || r.ID != "compute_org" {
		t.Fatalf("wildcard rule should govern an unnamed model, got %q ok=%v", r.ID, ok)
	}
	// A named model gets its own tighter rule.
	r, ok = pol.Rule(PlaneCompute, "anthropic/opus", ScopeOrg)
	if !ok || r.ID != "compute_org_slow_model" {
		t.Fatalf("an exact rule must win over the wildcard, got %q ok=%v", r.ID, ok)
	}
	// A scope kind no rule covers stays uncapped even with a wildcard present.
	if _, ok := pol.Rule(PlaneCompute, "anthropic/haiku", ScopeAPIKey); ok {
		t.Error("the wildcard is per scope kind; an uncovered kind must stay uncapped")
	}
}
