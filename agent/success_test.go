package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func fp(v float64) *float64 { return &v }

// TestCheckSuccess pins the criterion ladder: a criterion is met only by a
// present, VERIFIED fact within bound; every other case is a typed discrepancy.
func TestCheckSuccess(t *testing.T) {
	t.Parallel()

	verified := func(key string, v any) Fact {
		return Fact{Key: key, Value: v, Status: FactVerified, Source: "reconcile"}
	}

	cases := []struct {
		name     string
		criteria []shadway.Constraint
		world    WorldState
		want     []Discrepancy
	}{
		{
			name: "no criteria is trivially met",
			want: nil,
		},
		{
			name:     "verified fact in the set is met",
			criteria: []shadway.Constraint{{Key: "subscription_status", OneOf: []any{"cancelled"}}},
			world:    WorldState{Facts: []Fact{verified("subscription_status", "cancelled")}},
			want:     nil,
		},
		{
			name:     "verified numeric fact within bound is met",
			criteria: []shadway.Constraint{{Key: "price_minor", Max: fp(420)}},
			world:    WorldState{Facts: []Fact{verified("price_minor", float64(390))}},
			want:     nil,
		},
		{
			name:     "missing fact is a discrepancy",
			criteria: []shadway.Constraint{{Key: "subscription_status", OneOf: []any{"cancelled"}}},
			world:    WorldState{},
			want:     []Discrepancy{{Fact: "subscription_status", Reason: discrepancyMissing}},
		},
		{
			name:     "an asserted-but-unverified fact does not count",
			criteria: []shadway.Constraint{{Key: "subscription_status", OneOf: []any{"cancelled"}}},
			world: WorldState{Facts: []Fact{
				{Key: "subscription_status", Value: "cancelled", Status: FactAsserted},
			}},
			want: []Discrepancy{{Fact: "subscription_status", Reason: discrepancyUnverified}},
		},
		{
			name:     "a conflicted fact does not count either",
			criteria: []shadway.Constraint{{Key: "price_minor", Max: fp(420)}},
			world: WorldState{Facts: []Fact{
				{Key: "price_minor", Value: float64(390), Status: FactConflicted},
			}},
			want: []Discrepancy{{Fact: "price_minor", Reason: discrepancyUnverified}},
		},
		{
			name:     "verified but out of bounds is a discrepancy",
			criteria: []shadway.Constraint{{Key: "price_minor", Max: fp(420)}},
			world:    WorldState{Facts: []Fact{verified("price_minor", float64(500))}},
			want:     []Discrepancy{{Fact: "price_minor", Reason: discrepancyOutOfBounds}},
		},
		{
			name: "multiple criteria report every unmet one, in order",
			criteria: []shadway.Constraint{
				{Key: "subscription_status", OneOf: []any{"cancelled"}},
				{Key: "refund_minor", Min: fp(100)},
			},
			world: WorldState{Facts: []Fact{verified("refund_minor", float64(50))}},
			want: []Discrepancy{
				{Fact: "subscription_status", Reason: discrepancyMissing},
				{Fact: "refund_minor", Reason: discrepancyOutOfBounds},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkSuccess(tc.criteria, tc.world)
			if len(got) != len(tc.want) {
				t.Fatalf("discrepancies = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("discrepancy %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}
