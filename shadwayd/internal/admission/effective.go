package admission

import (
	"context"
	"sync"
	"time"
)

// CompiledRate is a rate rule after the layers have been intersected: the cap is
// concrete (an inherit or unlimited rate collapses to "no rate rule" and is never
// compiled). Period and Burst come along so the GCRA state update is fully
// specified without re-reading the policy.
type CompiledRate struct {
	Algorithm Algorithm
	Rate      int64 // sustained Units per Period; zero means allow none
	Period    time.Duration
	Burst     int64 // bucket depth in Units
}

// CompiledCapacity is a capacity rule after intersection: a concrete maximum
// occupancy. Unlimited or inherit collapses to "no capacity rule".
type CompiledCapacity struct {
	Max int64 // simultaneous leases; zero means allow none
}

// CompiledRule is the effective limit for one (plane, resource, scope-kind)
// dimension after the whole layer stack has been folded. It carries a stable ID
// so a decision naming this rule is reconstructible.
type CompiledRule struct {
	ID        string
	Plane     Plane
	Resource  string
	ScopeKind ScopeKind

	Rate     *CompiledRate
	Capacity *CompiledCapacity
}

// ruleKey identifies a dimension across layers: rules sharing a key are folded
// into one CompiledRule.
type ruleKey struct {
	plane     Plane
	resource  string
	scopeKind ScopeKind
}

// EffectivePolicy is the immutable, cached result of compiling one org and mode's
// policy layers. It is a read-only lookup; the authoritative admission
// transaction still verifies its epoch against the database, so a stale cache
// never grants more than the current policy allows.
type EffectivePolicy struct {
	ID    string // the policy revision this compiled from, recorded on decisions
	Epoch int64  // current-epoch pointer value at compile time
	rules map[ruleKey]CompiledRule
}

// ResourceAny is the wildcard resource: a rule declared on it governs every
// resource in its plane and scope kind that no more specific rule names. It is
// what lets a single platform default cap all models, action families, or
// operation kinds at once, since a request keys its rule by an exact resource (a
// model id, a capability family) and enumerating them in the policy would be
// brittle. A rule on the request's exact resource still wins over the wildcard.
const ResourceAny = "*"

// Rule returns the effective rule for a dimension, or false when nothing limits
// it. It prefers a rule on the exact resource and falls back to the wildcard
// [ResourceAny] rule for the plane and scope kind. A missing rule means "always
// allow" for that dimension: no layer imposed a concrete cap.
func (p EffectivePolicy) Rule(plane Plane, resource string, kind ScopeKind) (CompiledRule, bool) {
	if r, ok := p.rules[ruleKey{plane, resource, kind}]; ok {
		return r, true
	}
	r, ok := p.rules[ruleKey{plane, ResourceAny, kind}]
	return r, ok
}

// compile folds the layer documents, outermost first, into an immutable
// EffectivePolicy. Each dimension's cap is the intersection down the layers: an
// inner layer may tighten but never raise past an outer ceiling. A dimension
// whose folded cap stays inherit or unlimited imposes no limit and is omitted.
func compile(id string, epoch int64, docs []PolicyDocument) EffectivePolicy {
	// Fold in layer order so narrow always sees the accumulated outer ceiling as
	// its outer argument. Sorting by Layer keeps the result independent of the
	// order the loader returned the documents in.
	byLayer := map[Layer][]PolicyRule{}
	for _, d := range docs {
		byLayer[d.Layer] = append(byLayer[d.Layer], d.Rules...)
	}
	order := []Layer{LayerPlatform, LayerAllocation, LayerCustomer}

	type accum struct {
		key      ruleKey
		name     string // innermost declaring rule id, the tenant-facing name
		rate     Limit
		period   time.Duration
		burst    Limit
		hasRate  bool // any layer declared a rate rule for this dimension
		capacity Limit
		hasCap   bool
	}
	acc := map[ruleKey]*accum{}

	for _, layer := range order {
		for _, r := range byLayer[layer] {
			k := ruleKey{r.Plane, r.Resource, r.ScopeKind}
			a := acc[k]
			if a == nil {
				a = &accum{key: k, rate: InheritLimit(), burst: InheritLimit(), capacity: InheritLimit()}
				acc[k] = a
			}
			// The innermost layer to name this dimension wins the human-facing id:
			// prefer what the tenant configured, fall back to the allocation, then
			// the platform rule.
			a.name = r.ID
			if r.Rate != nil {
				a.hasRate = true
				a.rate = narrow(a.rate, r.Rate.Rate)
				a.burst = narrow(a.burst, r.Rate.Burst)
				if r.Rate.Period > 0 {
					a.period = r.Rate.Period
				}
			}
			if r.Capacity != nil {
				a.hasCap = true
				a.capacity = narrow(a.capacity, r.Capacity.Max)
			}
		}
	}

	rules := make(map[ruleKey]CompiledRule, len(acc))
	for k, a := range acc {
		cr := CompiledRule{ID: a.name, Plane: k.plane, Resource: k.resource, ScopeKind: k.scopeKind}
		if rate, ok := a.rate.Value(); ok && a.hasRate {
			burst, hasBurst := a.burst.Value()
			if !hasBurst {
				// No layer set a burst: default to one period's sustained rate, the
				// smallest depth that still lets the rate be reached.
				burst = rate
			}
			cr.Rate = &CompiledRate{Algorithm: AlgorithmGCRA, Rate: rate, Period: a.period, Burst: burst}
		}
		if max, ok := a.capacity.Value(); ok && a.hasCap {
			cr.Capacity = &CompiledCapacity{Max: max}
		}
		// A dimension every layer left uncapped compiles to nothing: no rate, no
		// capacity, so admission never consults it.
		if cr.Rate == nil && cr.Capacity == nil {
			continue
		}
		rules[k] = cr
	}
	return EffectivePolicy{ID: id, Epoch: epoch, rules: rules}
}

// StaticProvider serves one compiled policy for every org and mode: the platform
// defaults. It backs v1, where per-org overrides are seeded by ops tooling rather
// than a management API, so a single compiled envelope is the whole policy. It is
// immutable and safe to share across goroutines.
type StaticProvider struct {
	policy EffectivePolicy
}

// NewStaticProvider compiles docs once into the shared default policy.
func NewStaticProvider(docs []PolicyDocument) *StaticProvider {
	return &StaticProvider{policy: compile("polrev_platform_default", 0, docs)}
}

// Effective returns the shared default policy, ignoring org and mode.
func (p *StaticProvider) Effective(_ context.Context, _, _ string) (EffectivePolicy, error) {
	return p.policy, nil
}

// PolicyLoader reads the append-only policy layers for one org and mode and
// reports the current epoch and revision id. It is the seam the Postgres store
// implements; the resolver caches over it.
type PolicyLoader interface {
	Load(ctx context.Context, orgID, mode string) (docs []PolicyDocument, epoch int64, policyID string, err error)
}

// Resolver compiles and caches the effective policy per org and mode. The cache
// is a fast path only: entries expire after a TTL, and the admission transaction
// re-checks the epoch, so an urgent decrease binds within a transaction even
// before the cached copy expires. LISTEN/NOTIFY (a later phase) only shortens the
// staleness window.
type Resolver struct {
	loader PolicyLoader
	now    func() time.Time
	ttl    time.Duration

	mu    sync.Mutex
	cache map[string]cachedPolicy
}

type cachedPolicy struct {
	policy    EffectivePolicy
	expiresAt time.Time
}

// NewResolver builds a resolver over loader. now is injected so waits and tests
// never read the wall clock; ttl bounds how long a compiled policy is reused
// before recompiling.
func NewResolver(loader PolicyLoader, now func() time.Time, ttl time.Duration) *Resolver {
	return &Resolver{
		loader: loader,
		now:    now,
		ttl:    ttl,
		cache:  map[string]cachedPolicy{},
	}
}

// Resolve returns the effective policy for one org and mode, compiling and
// caching on a miss or after expiry. The returned policy is immutable and safe to
// share across goroutines.
func (r *Resolver) Resolve(ctx context.Context, orgID, mode string) (EffectivePolicy, error) {
	key := orgID + "\x00" + mode
	now := r.now()

	r.mu.Lock()
	if c, ok := r.cache[key]; ok && now.Before(c.expiresAt) {
		r.mu.Unlock()
		return c.policy, nil
	}
	r.mu.Unlock()

	docs, epoch, policyID, err := r.loader.Load(ctx, orgID, mode)
	if err != nil {
		return EffectivePolicy{}, err
	}
	policy := compile(policyID, epoch, docs)

	r.mu.Lock()
	r.cache[key] = cachedPolicy{policy: policy, expiresAt: now.Add(r.ttl)}
	r.mu.Unlock()
	return policy, nil
}

// Effective satisfies PolicyProvider by delegating to Resolve, so a Resolver can
// be dropped in wherever a StaticProvider was without the controller knowing which
// it holds. The controller's Invalidate seam finds the Invalidate method below by
// type assertion, so a cache drop on a policy-change signal still reaches it.
func (r *Resolver) Effective(ctx context.Context, orgID, mode string) (EffectivePolicy, error) {
	return r.Resolve(ctx, orgID, mode)
}

// Invalidate drops any cached policy for one org and mode, so the next Resolve
// recompiles. A policy-change notification calls this; correctness never depends
// on it, because entries also expire and the epoch is re-checked in the
// admission transaction.
func (r *Resolver) Invalidate(orgID, mode string) {
	key := orgID + "\x00" + mode
	r.mu.Lock()
	delete(r.cache, key)
	r.mu.Unlock()
}
