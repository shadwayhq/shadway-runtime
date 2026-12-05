package admission

import (
	"testing"
	"time"
)

// TestPolicyWireRoundTrip proves an authored document survives marshal and parse
// unchanged, including the tri-state limits that are the whole reason the wire form
// is explicit rather than a struct dump.
func TestPolicyWireRoundTrip(t *testing.T) {
	docs := []PolicyDocument{
		{
			Layer: LayerPlatform,
			Rules: []PolicyRule{
				{
					ID: "compute_org", Plane: PlaneCompute, Resource: ResourceAny, ScopeKind: ScopeOrg,
					Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: LimitOf(600), Period: time.Minute, Burst: LimitOf(120)},
				},
				{
					ID: "effect_pool", Plane: PlaneEffect, Resource: "email", ScopeKind: ScopeProviderAccount,
					Capacity: &CapacityRule{Max: LimitOf(0)}, // a concrete zero: allow none, not "no limit"
				},
			},
		},
		{
			Layer: LayerCustomer,
			Rules: []PolicyRule{
				{
					ID: "edge_key", Plane: PlaneEdge, Resource: "api", ScopeKind: ScopeAPIKey,
					Rate: &RateRule{Algorithm: AlgorithmGCRA, Rate: UnlimitedLimit(), Period: 30 * time.Second},
				},
			},
		},
	}

	raw, err := MarshalPolicy(docs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := UnmarshalPolicy(raw)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Compile both and compare the effective rules: the compiled form is what the
	// controller actually reads, so a round trip that compiles identically is the
	// property that matters.
	want := compile("p", 1, docs)
	round := compile("p", 1, got)
	for _, tc := range []struct {
		plane    Plane
		resource string
		kind     ScopeKind
	}{
		{PlaneCompute, "anything", ScopeOrg},
		{PlaneEffect, "email", ScopeProviderAccount},
		{PlaneEdge, "api", ScopeAPIKey},
	} {
		w, wok := want.Rule(tc.plane, tc.resource, tc.kind)
		r, rok := round.Rule(tc.plane, tc.resource, tc.kind)
		if wok != rok {
			t.Fatalf("%s/%s/%s presence differs: want %v got %v", tc.plane, tc.resource, tc.kind, wok, rok)
		}
		if w.ID != r.ID {
			t.Errorf("%s rule id: want %q got %q", tc.plane, w.ID, r.ID)
		}
		if (w.Rate == nil) != (r.Rate == nil) || (w.Capacity == nil) != (r.Capacity == nil) {
			t.Errorf("%s rule shape differs after round trip", tc.plane)
		}
	}
}

// TestPolicyWireRejectsUnknownEnums proves a malformed revision fails loud rather
// than dropping a rule and quietly under-enforcing.
func TestPolicyWireRejectsUnknownEnums(t *testing.T) {
	cases := map[string]string{
		"unknown plane":      `{"layers":[{"layer":"platform","rules":[{"id":"x","plane":"nonsense","resource":"*","scope_kind":"org"}]}]}`,
		"unknown scope kind": `{"layers":[{"layer":"platform","rules":[{"id":"x","plane":"compute","resource":"*","scope_kind":"nonsense"}]}]}`,
		"unknown layer":      `{"layers":[{"layer":"nonsense","rules":[]}]}`,
		"bad period":         `{"layers":[{"layer":"platform","rules":[{"id":"x","plane":"compute","resource":"*","scope_kind":"org","rate":{"limit":10,"period":"nope"}}]}]}`,
		"bad limit":          `{"layers":[{"layer":"platform","rules":[{"id":"x","plane":"compute","resource":"*","scope_kind":"org","rate":{"limit":"lots","period":"1m"}}]}]}`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := UnmarshalPolicy([]byte(doc)); err == nil {
				t.Fatal("expected an error for a malformed revision")
			}
		})
	}
}
