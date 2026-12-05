// Package admission is the one place Shadway decides whether a scarce operation
// may proceed right now. It answers a single question, Allow / Deny / Defer,
// across four planes: the HTTP edge, compute (model calls), effects (provider
// actions), and provider bulkheads. One authoritative decision is made per
// scarce operation, atomically in Postgres; in-process buckets are soft
// protection that may over-admit and are never contractual.
//
// The split matters. AdmissionStore is an interface, and only the Postgres
// implementation ships. Redis may one day make the edge faster, but it must
// never be needed to make a decision correct: the durable rows in Postgres are
// the sole authority, and anything in memory is an optimization that fails open.
//
// Nothing here enforces yet. This file defines the vocabulary the later phases
// share: the verdict, the scope a limit binds to, the request a decision is made
// against, and the decision itself.
package admission

import "time"

// Verdict is the three-way outcome of an admission decision. It starts at one so
// the zero value is an explicit "unset", never an accidental Allow: a decision
// that was never made must not read as permission to proceed.
type Verdict int

const (
	// VerdictAllow admits the operation. It is the only verdict execution acts on,
	// and it is durable: a replay of the same admitted operation returns Allow
	// without re-charging any limit.
	VerdictAllow Verdict = iota + 1

	// VerdictDeny refuses the operation for a reason a retry cannot change: a
	// ceiling was reached, not transient pressure. It is durable and charges
	// nothing.
	VerdictDeny

	// VerdictDefer postpones the operation because a transient limit is momentarily
	// full. It is never memoized: the same logical operation must be able to move
	// from Defer to Allow once conditions change, so only the wait metadata
	// persists, never the verdict. A deferred operation charges nothing and never
	// reaches the model.
	VerdictDefer
)

// String renders a verdict for logs and metrics.
func (v Verdict) String() string {
	switch v {
	case VerdictAllow:
		return "allow"
	case VerdictDeny:
		return "deny"
	case VerdictDefer:
		return "defer"
	default:
		return "unset"
	}
}

// Plane names which of the four enforcement boundaries a request crosses. The
// planes stay distinct because their scarce resources, their algorithms, and the
// error a caller sees all differ.
type Plane int

const (
	// PlaneEdge is the HTTP front door: request-rate and connection admission,
	// keyed by client and by tenant, before any durable work begins.
	PlaneEdge Plane = iota + 1

	// PlaneCompute is model inference: per-tenant concurrency and rate over the
	// single model-driver chokepoint.
	PlaneCompute

	// PlaneEffect is a provider-affecting action seeking to claim its effect
	// intent: the authoritative decision that shares the effect-admission
	// transaction.
	PlaneEffect

	// PlaneProvider is the upstream bulkhead: per-credential concurrency and the
	// circuit breaker that shields a struggling vendor.
	PlaneProvider
)

// String renders a plane for logs and metrics.
func (p Plane) String() string {
	switch p {
	case PlaneEdge:
		return "edge"
	case PlaneCompute:
		return "compute"
	case PlaneEffect:
		return "effect"
	case PlaneProvider:
		return "provider"
	default:
		return "unset"
	}
}

// ScopeKind is the dimension a limit binds to. One operation is usually admitted
// against several scopes at once (an org rate, the specific key's rate, a
// provider-account's capacity), so scopes are a generic pair rather than a fixed
// set of columns: a new dimension is a new kind, not a schema change.
type ScopeKind int

const (
	// ScopeGlobal is the whole platform: a shared pool no single tenant owns.
	ScopeGlobal ScopeKind = iota + 1

	// ScopeOrg is one organization.
	ScopeOrg

	// ScopeAPIKey is one API key within an org, so a single key flooding trips its
	// own cap while the org keeps headroom, and many keys cannot bypass the org
	// cap.
	ScopeAPIKey

	// ScopeMandate is one mandate's authority. Mandate rate and capability limits
	// keep their exact rolling-window enforcement in the gateway; this kind exists
	// for platform limits that also key by mandate.
	ScopeMandate

	// ScopeProviderAccount is one credential pool at one provider. A Shadway-managed
	// account and a tenant's own BYOK account are distinct scopes, so one tenant's
	// throttling never bleeds into another's.
	ScopeProviderAccount

	// ScopeDestination is one outbound target (a phone number, a domain), for
	// limits that protect a specific recipient.
	ScopeDestination
)

// String renders a scope kind for logs, metrics, and the storage key.
func (k ScopeKind) String() string {
	switch k {
	case ScopeGlobal:
		return "global"
	case ScopeOrg:
		return "org"
	case ScopeAPIKey:
		return "api_key"
	case ScopeMandate:
		return "mandate"
	case ScopeProviderAccount:
		return "provider_account"
	case ScopeDestination:
		return "destination"
	default:
		return "unset"
	}
}

// ParseScopeKind maps a stored scope-kind string back to its kind, returning
// zero (an invalid kind) for an unknown value. It is the inverse of String, used
// when reading rows back out of storage.
func ParseScopeKind(s string) ScopeKind {
	switch s {
	case "global":
		return ScopeGlobal
	case "org":
		return ScopeOrg
	case "api_key":
		return ScopeAPIKey
	case "mandate":
		return ScopeMandate
	case "provider_account":
		return ScopeProviderAccount
	case "destination":
		return ScopeDestination
	default:
		return 0
	}
}

// Scope is one dimension a limit binds to: a kind and the id of the thing within
// it. A global scope carries an empty id. The pair is the key into every rate,
// capacity, and reservation row, so its String form must be stable.
type Scope struct {
	Kind ScopeKind
	ID   string
}

// String renders a scope as "kind/id", or just "kind" for a global scope. It is
// the stable key used in storage rows and in a decision's audit line.
func (s Scope) String() string {
	if s.ID == "" {
		return s.Kind.String()
	}
	return s.Kind.String() + "/" + s.ID
}

// Request is one operation seeking admission, resolved to the scopes the policy
// says it must clear. It is the pure input to a decision: everything a decision
// depends on is here, so the decision function itself touches no clock and no
// context.
type Request struct {
	OrgID string
	Mode  string // "live" or "test"

	Plane    Plane
	Resource string // route family, model, capability, or provider being admitted

	// Scopes the policy resolved for this operation. A decision must clear every
	// scope; the first that refuses sets the verdict.
	Scopes []Scope

	// OperationID is the durable identity of the work, used to make the decision
	// idempotent under replay. It is empty at the edge, where no durable operation
	// exists yet.
	OperationID string

	// Attempt is the physical attempt index for a compute call, so a genuine retry
	// (a 429 then a 500 then success is three physical calls) charges each attempt
	// while a DBOS replay of one attempt does not. It is owned by the retry
	// controller, never inferred here, and is zero outside the compute plane.
	Attempt int

	// Units is how much of the limit this operation consumes, for weighted limits.
	// One for an unweighted operation.
	Units int64

	// Now is the decision time, injected so durable waits and tests never read the
	// wall clock directly.
	Now time.Time
}

// Decision is the result of an admission attempt. It names the verdict and, so a
// denial or a wait is fully explainable after the fact, exactly what decided it:
// which immutable policy revision, which rule, and (for a Defer) when to retry.
type Decision struct {
	Verdict Verdict

	// Code is the stable apierror code a Deny or Defer surfaces, so the four limit
	// categories stay distinguishable on the wire.
	Code string

	// RetryAt is when a deferred operation should re-attempt admission. It is
	// required for VerdictDefer and zero otherwise.
	RetryAt time.Time

	// PolicyID is the immutable policy revision that decided, so the decision is
	// always reconstructible even after the policy changes.
	PolicyID string

	// Rule is the identity of the rule that fired, so a decision reads precisely as
	// "defer / rule=org_phone_hourly_v7 / policy=polrev_x / scope=org/acme".
	Rule string
}
