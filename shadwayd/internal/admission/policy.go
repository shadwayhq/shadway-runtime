package admission

import "time"

// Limit is a tri-state cap. The three states are deliberately distinct so a
// missing value never reads as a real one:
//
//   - inherit (the zero value): this layer expresses no opinion; take the layer
//     above.
//   - unlimited: this layer grants no cap of its own, where it is allowed to.
//   - a concrete value, including zero: an exact ceiling. Zero means "allow
//     none", which is a real limit, not an absent one.
//
// Integer zero is never overloaded to mean "absent". That is the whole reason
// this is a type and not a bare int64 or a *int64.
type Limit struct {
	state limitState
	value int64
}

type limitState int

const (
	limitInherit limitState = iota // zero value
	limitUnlimited
	limitConcrete
)

// InheritLimit is the absent limit: defer to the layer above. It is the zero
// value, so an unset Limit inherits by default.
func InheritLimit() Limit { return Limit{} }

// UnlimitedLimit grants no cap at this layer, where the layer is allowed to.
func UnlimitedLimit() Limit { return Limit{state: limitUnlimited} }

// LimitOf is a concrete ceiling. A value of zero means "allow none".
func LimitOf(n int64) Limit { return Limit{state: limitConcrete, value: n} }

// IsInherit reports whether the limit defers to the layer above.
func (l Limit) IsInherit() bool { return l.state == limitInherit }

// IsUnlimited reports whether the limit grants no cap.
func (l Limit) IsUnlimited() bool { return l.state == limitUnlimited }

// Value returns the concrete ceiling and true, or zero and false when the limit
// is inherit or unlimited. A concrete zero returns (0, true), which is a real
// "allow none" and must not be confused with the false case.
func (l Limit) Value() (int64, bool) {
	if l.state == limitConcrete {
		return l.value, true
	}
	return 0, false
}

// narrow composes an outer ceiling with an inner layer's opinion. An inner layer
// may only tighten: it can add a cap or lower one, never raise past the outer
// ceiling. This is the intersection that makes the policy hierarchy safe, so a
// customer setting can never grant more than its allocation allows.
//
//   - inner inherit or unlimited: no new constraint, the outer ceiling stands.
//   - inner concrete against an outer with no numeric cap: the inner cap applies.
//   - inner concrete against an outer cap: the smaller of the two wins.
func narrow(outer, inner Limit) Limit {
	iv, ok := inner.Value()
	if !ok {
		return outer
	}
	ov, hasOuter := outer.Value()
	if hasOuter && ov < iv {
		return outer
	}
	return LimitOf(iv)
}

// Algorithm selects how a rate rule accounts for arrivals. GCRA is the only one
// in v1; the enum leaves room without overloading the zero value with a real
// algorithm.
type Algorithm int

const (
	// AlgorithmGCRA is the generic cell rate algorithm, a token-bucket equivalent
	// with a rigorous notion of burst. Platform and enterprise rates use it.
	AlgorithmGCRA Algorithm = iota + 1
)

// RateRule caps the sustained arrival rate over a scope, with a bounded burst.
// It says nothing about concurrency: a rate rule limits how often work may start,
// a capacity rule limits how much runs at once.
type RateRule struct {
	Algorithm Algorithm

	// Rate is the sustained ceiling of Units per Period. Unlimited means the scope
	// is not rate-limited at this layer; a concrete zero forbids all arrivals.
	Rate   Limit
	Period time.Duration

	// Burst is the bucket depth: how many Units may arrive at once before the
	// sustained rate binds. Inherit falls back to one period's worth.
	Burst Limit
}

// CapacityRule caps concurrent occupancy of a scarce pool. It is enforced with a
// strict semaphore, not a count-under-cap read, so competitors for the same pool
// cannot both slip past the ceiling.
type CapacityRule struct {
	// Max is the greatest number of simultaneous leases. Unlimited means no
	// concurrency cap at this layer; a concrete zero forbids all occupancy.
	Max Limit
}

// PolicyRule is one enforceable limit with stable identity. The identity is not
// decoration: a decision states exactly which rule fired, so a Defer or Deny is
// explainable and a specific rule can be found in the effective policy again. A
// rule carries a rate, a capacity, or both; a rule with neither is inert.
type PolicyRule struct {
	ID        string // stable, appears verbatim in a Decision's Rule field
	Plane     Plane
	Resource  string
	ScopeKind ScopeKind

	Rate     *RateRule
	Capacity *CapacityRule
}

// Layer names one tier of the policy hierarchy, outermost first. The effective
// limit is the intersection down this order: an inner layer may tighten an outer
// ceiling but never loosen it. Mandate authority is deliberately absent here: it
// keeps its exact rolling-window enforcement in the gateway and is untouched by
// this subsystem.
type Layer int

const (
	// LayerPlatform is the platform safety envelope: the absolute ceiling no
	// tenant may exceed, for abuse prevention and shared-resource protection.
	LayerPlatform Layer = iota + 1

	// LayerAllocation is the commercial or service allocation a tenant was sold or
	// assigned. It may only tighten the platform ceiling.
	LayerAllocation

	// LayerCustomer is customer-configured policy: a tenant tuning its own limits
	// down. It may only tighten the allocation, never raise past it.
	LayerCustomer
)

// PolicyDocument is the set of rules declared at one layer for one org and mode.
// It is stored as an append-only revision so any PolicyID recorded on a decision
// is always reconstructible.
type PolicyDocument struct {
	Layer Layer
	Rules []PolicyRule
}
