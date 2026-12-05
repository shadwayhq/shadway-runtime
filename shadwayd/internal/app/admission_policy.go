package app

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// defaultPolicyID is the revision id a decision records when an org has no
// configured policy and clears the compiled platform defaults. It matches the id
// the plain static provider used, so the audit vocabulary is stable across the
// switch to the database-backed resolver.
const defaultPolicyID = "polrev_platform_default"

// policyCacheTTL bounds how long the resolver reuses a compiled policy before
// reloading. It is a staleness ceiling only: the effect-admission transaction
// re-checks the epoch so an urgent decrease binds at once, and a policy-change
// NOTIFY invalidates the entry early. A short window keeps a raised limit from
// lagging without hammering the database.
const policyCacheTTL = 30 * time.Second

// buildAdmissionPolicy constructs the shared effective-policy provider: a caching
// resolver over the database, falling back to the compiled platform defaults for
// an org with no configured revision. It is one instance shared by every plane, so
// a cache entry and its invalidation are shared too.
func buildAdmissionPolicy(cfg config.Config, store *storage.Store, clock shadway.Clock) admission.PolicyProvider {
	loader := dbPolicyLoader{store: store, defaults: platformDefaults(cfg)}
	return admission.NewResolver(loader, clock.Now, policyCacheTTL)
}

// dbPolicyLoader reads an org and mode's current policy revision and parses it into
// documents, or serves the platform defaults when none is configured. It is the
// seam the resolver caches over.
type dbPolicyLoader struct {
	store    *storage.Store
	defaults []admission.PolicyDocument
}

// Load implements admission.PolicyLoader.
func (l dbPolicyLoader) Load(ctx context.Context, orgID, mode string) ([]admission.PolicyDocument, int64, string, error) {
	document, epoch, policyID, found, err := l.store.LoadCurrentPolicy(ctx, orgID, mode)
	if err != nil {
		return nil, 0, "", err
	}
	if !found {
		// No configured revision: the platform defaults are authoritative at epoch 0,
		// which is what the effect-admission transaction's epoch check expects for an
		// org with no policy row.
		return l.defaults, 0, defaultPolicyID, nil
	}
	docs, err := admission.UnmarshalPolicy(document)
	if err != nil {
		return nil, 0, "", err
	}
	return docs, epoch, policyID, nil
}

// platformDefaults is the compiled platform safety envelope: the absolute rate
// ceilings that apply to every org until a seeded per-org revision tightens them.
// It carries every plane's rules in one document, so a single provider serves the
// edge, compute, and effect controllers alike; each consults only its own plane.
//
// The compute and effect rules bind on the wildcard resource, so one per-org rate
// governs every model and every action family without enumerating them. A zero
// configured ceiling omits the rule rather than emitting a rate of zero, which
// would deny all rather than impose no limit.
func platformDefaults(cfg config.Config) []admission.PolicyDocument {
	rate := func(perMinute int) *admission.RateRule {
		return &admission.RateRule{
			Algorithm: admission.AlgorithmGCRA,
			Rate:      admission.LimitOf(int64(perMinute)),
			Period:    time.Minute,
		}
	}

	rules := []admission.PolicyRule{
		// Edge: a per-org and a per-key ceiling on the api surface. The soft in-process
		// shield is sized separately; these are the authoritative Postgres rates.
		{ID: "edge_org_rate", Plane: admission.PlaneEdge, Resource: "api", ScopeKind: admission.ScopeOrg, Rate: rate(cfg.Edge.OrgPerMinute)},
		{ID: "edge_key_rate", Plane: admission.PlaneEdge, Resource: "api", ScopeKind: admission.ScopeAPIKey, Rate: rate(cfg.Edge.KeyPerMinute)},
	}
	if cfg.Admission.ComputeOrgPerMinute > 0 {
		rules = append(rules, admission.PolicyRule{
			ID: "compute_org_rate", Plane: admission.PlaneCompute, Resource: admission.ResourceAny,
			ScopeKind: admission.ScopeOrg, Rate: rate(cfg.Admission.ComputeOrgPerMinute),
		})
	}
	if cfg.Admission.EffectOrgPerMinute > 0 {
		rules = append(rules, admission.PolicyRule{
			ID: "effect_org_rate", Plane: admission.PlaneEffect, Resource: admission.ResourceAny,
			ScopeKind: admission.ScopeOrg, Rate: rate(cfg.Admission.EffectOrgPerMinute),
		})
	}

	return []admission.PolicyDocument{{Layer: admission.LayerPlatform, Rules: rules}}
}

var _ admission.PolicyLoader = dbPolicyLoader{}

// policyInvalidatorOf returns the provider's cache-drop hook, or nil when the
// provider does not cache (the static default). The wake service calls it on a
// policy-change signal so a raised limit binds before the resolver's TTL expires.
func policyInvalidatorOf(p admission.PolicyProvider) func(orgID, mode string) {
	if inv, ok := p.(interface{ Invalidate(string, string) }); ok {
		return inv.Invalidate
	}
	return nil
}
