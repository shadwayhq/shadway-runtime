package admission

import (
	"context"
	"time"
)

// PolicyProvider gives the controller the effective policy for one org and mode.
// A static provider (compiled platform defaults) backs v1; a database-backed
// provider that reads per-org overrides replaces it later without touching the
// controller. The controller depends on this narrow seam, not on the resolver.
type PolicyProvider interface {
	Effective(ctx context.Context, orgID, mode string) (EffectivePolicy, error)
}

// RateStore is the authoritative rate mechanism the controller drives: it locks
// the (rule, scope) row, evaluates the arrival, and persists the result in one
// transaction. storage.Store satisfies it.
type RateStore interface {
	AdmitRate(ctx context.Context, ruleID string, scope Scope, rate CompiledRate, cost int64, now time.Time) (RateOutcome, error)
}

// Controller turns a Request into a Decision. It resolves the effective policy,
// then consults the authoritative Postgres state for each scope the operation
// must clear. It holds no mutable state of its own; all authority lives in the
// store.
type Controller struct {
	policy PolicyProvider
	rate   RateStore

	// meter records edge and compute verdicts for observability. It is soft and
	// nil-safe: a controller with no meter still decides identically.
	meter *Meter
}

// NewController wires a controller over a policy provider and the rate store.
func NewController(policy PolicyProvider, rate RateStore) *Controller {
	return &Controller{policy: policy, rate: rate}
}

// WithMeter attaches an observability meter and returns the controller, so a
// construction site can opt in with one chained call. A nil meter leaves
// observability off.
func (c *Controller) WithMeter(m *Meter) *Controller {
	c.meter = m
	return c
}

// Invalidate drops the cached policy for one org and mode when the provider caches
// (the database-backed resolver does; the static provider does not). It is how the
// effect-admission retry refreshes a plan the transaction found stale before trying
// once more, so an urgent limit change binds without waiting out a cache TTL.
func (c *Controller) Invalidate(orgID, mode string) {
	if inv, ok := c.policy.(interface{ Invalidate(string, string) }); ok {
		inv.Invalidate(orgID, mode)
	}
}

// AdmitEdge decides an HTTP-edge request. The edge never durably waits: a scope
// over its rate yields a Defer verdict carrying RetryAt, which the middleware
// renders as 429 plus Retry-After. Every scope the request names must clear; the
// first that refuses decides. A scope with no rule imposes no limit.
//
// The edge decision is authoritative on the counter (the GCRA row is charged in
// Postgres) even though the caller only rejects rather than parks: two edges
// admitting concurrently cannot both pass a burst-1 window, because the row lock
// serializes them.
func (c *Controller) AdmitEdge(ctx context.Context, req Request) (Decision, error) {
	return c.admitRatePlane(ctx, req, PlaneEdge, deferCodeEdge, denyCodeEdge)
}

// AdmitCompute decides a model-inference request. Like the edge, it is a pure rate
// decision (a per-org concurrency semaphore is a later refinement): every scope the
// request names must clear its compute rate rule. A Defer is returned with RetryAt
// so the model-driver decorator can turn it into a retriable rate-limited error the
// existing inference backoff already honors, rather than a durable park.
func (c *Controller) AdmitCompute(ctx context.Context, req Request) (Decision, error) {
	return c.admitRatePlane(ctx, req, PlaneCompute, deferCodeCompute, denyCodeCompute)
}

// admitRatePlane is the shared GCRA-over-scopes decision for the planes whose
// admission is rate only (edge and compute): every scope with a rate rule must
// clear it, the first that refuses decides, and a rate of zero is a hard Deny so a
// caller does not keep retrying a window that will never open.
func (c *Controller) admitRatePlane(ctx context.Context, req Request, plane Plane, deferCode, denyCode string) (Decision, error) {
	pol, err := c.policy.Effective(ctx, req.OrgID, req.Mode)
	if err != nil {
		return Decision{}, err
	}

	cost := max(req.Units, 1)

	for _, scope := range req.Scopes {
		rule, ok := pol.Rule(plane, req.Resource, scope.Kind)
		if !ok || rule.Rate == nil {
			continue
		}
		if rule.Rate.Rate == 0 {
			c.meter.Verdict(plane, VerdictDeny)
			return Decision{Verdict: VerdictDeny, Code: denyCode, PolicyID: pol.ID, Rule: rule.ID}, nil
		}
		out, err := c.rate.AdmitRate(ctx, rule.ID, scope, *rule.Rate, cost, req.Now)
		if err != nil {
			return Decision{}, err
		}
		if !out.Admitted {
			c.meter.Verdict(plane, VerdictDefer)
			return Decision{
				Verdict: VerdictDefer, Code: deferCode, RetryAt: out.RetryAt,
				PolicyID: pol.ID, Rule: rule.ID,
			}, nil
		}
	}
	c.meter.Verdict(plane, VerdictAllow)
	return Decision{Verdict: VerdictAllow, PolicyID: pol.ID}, nil
}

// Edge and compute verdicts speak the existing rate_limited vocabulary: the HTTP
// contract already declares it (429, retryable), and a rate-limited inference error
// is already retriable on the driver's backoff path, so no caller learns a new code.
const (
	deferCodeEdge    = "rate_limited"
	denyCodeEdge     = "rate_limited"
	deferCodeCompute = "rate_limited"
	denyCodeCompute  = "rate_limited"
)
