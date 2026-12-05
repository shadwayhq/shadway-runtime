package shadway

import (
	"math"
	"testing"
)

// fp lifts a literal to the pointer form [Constraint] bounds use.
func fp(v float64) *float64 { return &v }

// TestConstraintSatisfies pins the value-bound semantics directly, at the type
// that now owns them (moved out of the gateway so success-criteria checking and
// param matching share one definition). It judges a PRESENT value only —
// presence is the caller's job — so every case passes a value.
func TestConstraintSatisfies(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c    Constraint
		v    any
		want bool
	}{
		{"no operators admits any present value", Constraint{Key: "k"}, "anything", true},
		{"min inclusive lower bound", Constraint{Key: "k", Min: fp(500)}, float64(500), true},
		{"below min fails", Constraint{Key: "k", Min: fp(500)}, float64(499), false},
		{"max inclusive upper bound", Constraint{Key: "k", Max: fp(420)}, float64(420), true},
		{"above max fails", Constraint{Key: "k", Max: fp(420)}, float64(421), false},
		{"within range", Constraint{Key: "k", Min: fp(1), Max: fp(10)}, float64(5), true},
		{"int widens to numeric", Constraint{Key: "k", Max: fp(10)}, 5, true},
		{"int64 widens to numeric", Constraint{Key: "k", Max: fp(10)}, int64(5), true},
		{"numeric bound rejects a non-numeric value", Constraint{Key: "k", Max: fp(10)}, "5", false},
		{"one_of admits a listed value", Constraint{Key: "k", OneOf: []any{"a", "b"}}, "b", true},
		{"one_of rejects an unlisted value", Constraint{Key: "k", OneOf: []any{"a", "b"}}, "c", false},
		{"one_of compares maps without panicking", Constraint{Key: "k", OneOf: []any{map[string]any{"a": float64(1)}}}, map[string]any{"a": float64(1)}, true},
		{"one_of compares slices without panicking", Constraint{Key: "k", OneOf: []any{[]any{"a", float64(1)}}}, []any{"a", float64(1)}, true},
		{"numeric bound rejects NaN", Constraint{Key: "k", Max: fp(10)}, math.NaN(), false},
		{"numeric bound rejects positive infinity", Constraint{Key: "k", Max: fp(10)}, math.Inf(1), false},
		{"non-finite bound fails closed", Constraint{Key: "k", Max: fp(math.NaN())}, float64(5), false},
		{"all operators must hold — in range but not in set", Constraint{
			Key: "k", Min: fp(1), Max: fp(10), OneOf: []any{float64(3), float64(7)},
		}, float64(5), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.Satisfies(tc.v); got != tc.want {
				t.Errorf("Satisfies(%v) = %v, want %v", tc.v, got, tc.want)
			}
		})
	}
}
