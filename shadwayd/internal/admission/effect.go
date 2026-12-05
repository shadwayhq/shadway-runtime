package admission

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// capacityDeferFloor is how far ahead a capacity Defer sets its retry when no slot
// is free. Unlike a rate window, a full pool has no arithmetic clear time: a slot
// frees when a holder releases, which the early-wake path (a later phase) signals.
// The floor is only the durable fallback that re-attempts admission if that signal
// is lost, so it is a coarse backstop, not a tuned interval.
const capacityDeferFloor = 30 * time.Second

// EffectScope is one dimension an effect must clear, resolved from the effective
// policy: the rule that governs it, the scope it binds to, and the compiled rate
// and capacity that rule imposes. A nil Rate or Capacity means that dimension is
// uncapped for this scope, so admission does not consult it.
type EffectScope struct {
	RuleID   string
	Scope    Scope
	Rate     *CompiledRate
	Capacity *CompiledCapacity
}

// EffectPlan is the immutable admission plan for one effect, compiled from the
// effective policy outside the transaction and bound atomically inside it. It
// names the scopes to clear, the policy revision and epoch it compiled from (so
// the transaction can refuse a stale plan), and how a capacity lease this effect
// takes should be held.
//
// A plan with no scopes imposes no platform rate or capacity limit: admission then
// reduces to the entitlement-and-intent decision that predates this subsystem,
// which is what makes wiring a caller onto AdmitEffect behavior-preserving until a
// policy actually defines effect-plane rules.
type EffectPlan struct {
	PolicyID string
	Epoch    int64
	Resource string
	Scopes   []EffectScope

	// Class is how long a capacity lease this effect acquires is held, and LeaseTTL
	// is the reaper backstop for a holder that dies without releasing. Both are
	// unused when no scope in the plan carries a capacity rule.
	Class    LeaseClass
	LeaseTTL time.Duration
}

// PlanEffect resolves the effective policy for the request and compiles the effect
// plan: every PlaneEffect rule that governs one of the request's scopes, with its
// concrete rate and capacity. class and ttl describe how a capacity lease this
// effect takes is held; they track the scarce resource's real occupancy (a browser
// session or phone call holds its slot for the session, a one-shot send only across
// the transport call), so they are the caller's to state, not the policy's.
func (c *Controller) PlanEffect(ctx context.Context, req Request, class LeaseClass, ttl time.Duration) (EffectPlan, error) {
	pol, err := c.policy.Effective(ctx, req.OrgID, req.Mode)
	if err != nil {
		return EffectPlan{}, err
	}
	plan := EffectPlan{
		PolicyID: pol.ID, Epoch: pol.Epoch, Resource: req.Resource,
		Class: class, LeaseTTL: ttl,
	}
	for _, scope := range req.Scopes {
		rule, ok := pol.Rule(PlaneEffect, req.Resource, scope.Kind)
		if !ok {
			continue
		}
		plan.Scopes = append(plan.Scopes, EffectScope{
			RuleID: rule.ID, Scope: scope, Rate: rule.Rate, Capacity: rule.Capacity,
		})
	}
	return plan, nil
}

// CapacityDeferRetry is when a capacity Defer should re-attempt admission, given
// the decision time. It exists so the storage transaction and its tests agree on
// the backstop without duplicating the floor.
func CapacityDeferRetry(now time.Time) time.Time { return now.Add(capacityDeferFloor) }

// Effect verdict codes, shared by the controller that plans an effect and the
// storage transaction that binds it. A pool that is momentarily full defers under
// CodeCapacityLimited; a rate window that is spent defers under CodeRateLimited; a
// rule set to zero is a hard block denied under the same rate vocabulary, so a
// caller need learn no new code for "you may not do this at all".
const (
	CodeCapacityLimited = "capacity_limited"
	CodeRateLimited     = "rate_limited"
)

// DeferError carries a transient admission Defer up through the effect path as an
// error, so the code that placed the effect can distinguish "wait and re-attempt
// the same operation" from a real failure. The agent loop unwraps it into a
// durable wait: the operation is not failed, its id is not burned, and nothing was
// charged. Every error that is not a DeferError is a genuine failure.
type DeferError struct {
	RetryAt  time.Time
	Code     string
	Rule     string
	PolicyID string
	Scope    Scope
}

// Error renders the defer as a diagnostic line naming exactly what deferred it.
func (e *DeferError) Error() string {
	return fmt.Sprintf("admission defer: rule=%s policy=%s scope=%s retry_at=%s",
		e.Rule, e.PolicyID, e.Scope, e.RetryAt.UTC().Format(time.RFC3339))
}

// AsDefer reports whether err is (or wraps) an admission Defer, returning it so the
// caller can read its RetryAt. It is how the agent loop tells a deferral apart from
// a failure without depending on the storage layer's types.
func AsDefer(err error) (*DeferError, bool) {
	var d *DeferError
	if errors.As(err, &d) {
		return d, true
	}
	return d, false
}
