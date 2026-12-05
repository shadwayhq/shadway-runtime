// Package retrieval is the runtime side of evidence sourcing: the pure gateway
// that decides whether a mandate may search or fetch from a source instance,
// the pure router that maps information needs to the instances that can
// serve them, and the retriever that runs an allowed request against an
// adapter and turns what comes back into artifacts and ledger records.
//
// The same rule as actions applies: the model proposes a retrieval, the
// runtime disposes. Evaluate is a pure function of the signed mandate, the
// instance record, and the request, and it fails closed.
package retrieval

import (
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/source"
)

// RequestKind is which adapter surface a retrieval uses.
type RequestKind string

// Request kinds.
const (
	KindSearch RequestKind = "search"
	KindFetch  RequestKind = "fetch"
	KindQuery  RequestKind = "query"
	KindLookup RequestKind = "lookup"
)

// Request is what the gateway rules on. Scope is the scope a search, query,
// or lookup asks for; empty asks for everything, which only an unscoped
// grant permits. A fetch carries no scope.
type Request struct {
	Kind             RequestKind
	SourceInstanceID string
	Scope            source.Scope
	// Now is the evaluation instant, injected so replay is deterministic.
	Now time.Time
}

// RetrievalState is the running retrieval tally the count and cost budgets are
// evaluated against. The caller (the resolver step) owns it and passes a
// snapshot in; the gateway never mutates or persists it. Both fields are facts
// the caller ACCUMULATED from allowed retrievals, never anything the model
// supplied. A negative value can only be corrupt state and fails closed.
type RetrievalState struct {
	// RetrievalCount is how many retrievals have already been authorized under
	// this mandate, capped by [shadway.Limits.MaxRetrievals].
	RetrievalCount int
	// RetrievalSpentNanoUSD is cumulative authorized retrieval cost in nano-USD,
	// capped by [shadway.Limits.MaxRetrievalSpendNanoUSD].
	RetrievalSpentNanoUSD int64
}

// Decision is the gateway's ruling. Reason is stable and machine-readable,
// never prose. EffectiveScope is the scope the adapter must enforce when
// Allow is true: request ∩ grant ∩ instance ceiling.
type Decision struct {
	Allow          bool
	Reason         string
	MandateVersion int
	EffectiveScope source.Scope
}

// Reasons a retrieval is denied. Each names the check that failed.
const (
	ReasonAllowed              = "allowed"
	ReasonNoSource             = "no_source"
	ReasonInstanceMismatch     = "instance_mismatch"
	ReasonSourceDisabled       = "source_disabled"
	ReasonSourceRequiresAction = "source_requires_action"
	ReasonScopeExceeded        = "scope_exceeded"
	ReasonModeUnsupported      = "mode_unsupported"
	ReasonMandateExpired       = "mandate_expired"
	ReasonInvalidRequest       = "invalid_request"
	ReasonRetrievalsExhausted  = "retrievals_exhausted"
	ReasonRetrievalSpent       = "retrieval_spend_exceeded"
	ReasonInvalidState         = "invalid_state"
)

// Evaluate rules on one retrieval. It denies unless every check passes:
// the mandate names the instance, the instance record is the one the request
// named and is active, the mandate has not expired, the adapter declares the
// requested mode, the requested scope lies inside the grant, and the mandate's
// retrieval count and cost budgets still have room. st is the running retrieval
// tally the budgets are checked against; the zero value is a mandate that has
// retrieved nothing yet.
func Evaluate(m shadway.Mandate, inst source.Instance, req Request, st RetrievalState) Decision {
	deny := func(reason string) Decision {
		return Decision{Reason: reason, MandateVersion: m.Version}
	}
	if req.SourceInstanceID == "" || req.Kind == "" {
		return deny(ReasonInvalidRequest)
	}
	// The running tally is an authorization input owned by the resolver. A
	// negative value can only be corrupt state; treating it as unused capacity
	// would fail open.
	if st.RetrievalCount < 0 || st.RetrievalSpentNanoUSD < 0 {
		return deny(ReasonInvalidState)
	}
	if !m.ExpiresAt.IsZero() && !req.Now.Before(m.ExpiresAt) {
		return deny(ReasonMandateExpired)
	}
	grant, ok := grantFor(m, req.SourceInstanceID)
	if !ok {
		return deny(ReasonNoSource)
	}
	if inst.ID != req.SourceInstanceID {
		return deny(ReasonInstanceMismatch)
	}
	switch inst.Status {
	case source.StatusActive:
	case source.StatusRequiresAction:
		return deny(ReasonSourceRequiresAction)
	default:
		return deny(ReasonSourceDisabled)
	}
	if !modeDeclared(inst.Descriptor.Modes, req.Kind) {
		return deny(ReasonModeUnsupported)
	}
	// A fetch names one object and carries no scope; what it may read is
	// decided by the source's own authorization when the adapter runs as the
	// delegated principal. Search, query, and lookup carry a scope and must
	// stay inside the grant.
	if req.Kind != KindFetch && !req.Scope.Within(grant.Scope) {
		return deny(ReasonScopeExceeded)
	}
	// Budgets are quantitative ceilings on an already-authorized retrieval,
	// checked last so a request the mandate never permitted is refused on its
	// authority, not its cost. Both are structural — past the cap the mandate's
	// retrieval budget is spent — so a breach is a hard deny and the resolver
	// stops retrieving rather than a human being asked to bless one more search.
	if m.Limits.MaxRetrievals > 0 && st.RetrievalCount >= m.Limits.MaxRetrievals {
		return deny(ReasonRetrievalsExhausted)
	}
	if m.Limits.MaxRetrievalSpendNanoUSD > 0 && st.RetrievalSpentNanoUSD >= m.Limits.MaxRetrievalSpendNanoUSD {
		return deny(ReasonRetrievalSpent)
	}
	return Decision{
		Allow:          true,
		Reason:         ReasonAllowed,
		MandateVersion: m.Version,
		EffectiveScope: req.Scope.Intersect(grant.Scope).Intersect(inst.Scope),
	}
}

func grantFor(m shadway.Mandate, instanceID string) (shadway.SourceGrant, bool) {
	for _, g := range m.Sources {
		if g.SourceInstanceID == instanceID {
			return g, true
		}
	}
	return shadway.SourceGrant{}, false
}

// modeDeclared reports whether the adapter declared the surface the request
// uses. Fetch is the one surface every adapter implements.
func modeDeclared(modes source.Modes, kind RequestKind) bool {
	switch kind {
	case KindFetch:
		return true
	case KindSearch:
		return modes.Search
	case KindQuery:
		return modes.Query
	case KindLookup:
		return modes.Lookup
	}
	return false
}
