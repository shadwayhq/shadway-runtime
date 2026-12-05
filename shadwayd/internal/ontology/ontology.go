// Package ontology is the pure translation between what a mandate MEANS on the
// wire and what the runtime ENFORCES. It has one job and no side effects: turn a
// public [gen.Authority] (plus the objective, guidance, and the resolved
// capability catalog the service pins) into the runtime artifacts that carry it
// out — an unsigned [shadway.Mandate] and the [agent.Task] that runs it — and to
// own the mandate status matrix the service derives lifecycle from.
//
// It is deliberately pure: no database, no clock, no network. That is what makes
// the semantic contract testable in isolation and reproducible under replay — the
// same authority always compiles to the same signed bytes. Signing itself lives
// in the service, not here, because a signature is I/O against a key; the compiler
// stops at the bytes.
//
// # The two vocabularies it bridges
//
// The public contract and the runtime disagree about the word "capability", and
// reconciling them is the compiler's reason to exist:
//
//   - Publicly a capability is a named, registered ability ("email",
//     "billing.refund"); the agent grants a set of them and a mandate's authority
//     may attenuate to a subset.
//   - In the runtime a capability is the bare action NAMESPACE — the segment
//     [shadway.Action.Capability] returns, "email" from "email.send". The signed
//     mandate scopes namespaces ([shadway.Mandate.Capabilities]); a [shadway.Grant]
//     binds a namespace to its credential; allow rules match full action names.
//
// The service resolves each granted capability to a [Capability] here — its
// runtime namespace, its action vocabulary (a built-in expands to its provider's
// whole vocabulary; a custom capability contributes its single action), whether it
// bears spend, and the credential handle its channel receives — and the compiler
// synthesizes the mandate from that resolved fact. It never fetches; the catalog
// is the service's job, the mapping is the compiler's.
//
// # On importing generated types
//
// The compiler consumes [gen.Authority] and [gen.MandateStatus] directly rather
// than mirroring them in a hand-written domain shape. This is a considered choice:
// those types are the contract's canonical Go form, data with no behavior, and a
// mirror would be a second source of truth for the same shape — the exact drift
// the contract-first discipline exists to prevent. The dependency is data-only and
// one-directional; if a future boundary needs the compiler decoupled from codegen,
// introducing a mirror is a mechanical change.
package ontology

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// NeverExpires is the instant a mandate whose authority never lapses expires at.
// The public contract lets expires_at be null ("this authority does not expire"),
// but the runtime gateway expresses expiry as a concrete instant it denies past
// ([shadway.Mandate.Expired]). "Never" is therefore encoded as an instant so far
// out that Expired is false for the life of any real deployment, keeping the
// gateway's expiry check a single unconditional comparison with no null case.
var NeverExpires = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

// Input is everything the compiler needs to produce a mandate, all of it plain
// data the service has already resolved. The compiler treats every field as
// immutable fact and reads no ambient state.
type Input struct {
	// MandateID and TaskID identify the mandate and its first run. For run 1 the
	// task id equals the mandate id (see the tasks schema); the compiler does not
	// mint them.
	MandateID string
	TaskID    string

	// Version is the authority version being compiled — 1 at creation, n at the
	// nth amendment. It becomes [shadway.Mandate.Version], the value the gateway
	// pins each decision against.
	Version int

	// Principal is who granted the authority; Subject is the scope or counterparty
	// it applies against. Both ride in the signed bytes as provenance.
	Principal string
	Subject   string

	// Family is the task-family label surfaced in the prompt and telemetry
	// (e.g. the agent's name). It carries no authority.
	Family string

	// Objective is the natural-language goal, seeded into the prompt as
	// [agent.Task.Goal].
	Objective string

	// Guidance is the mandate's soft, model-weighed notes. It is NOT authority and
	// never enters the signed mandate; the compiler passes it through to
	// [Output.Guidance] so the service can persist it and feed it to the planner.
	Guidance []string

	// Deadline is the objective's due date (informational to the planner); zero
	// means none. ExpiresAt is the authority cutoff; zero means the authority never
	// lapses and compiles to [NeverExpires].
	Deadline  time.Time
	ExpiresAt time.Time

	// Authority is the public policy to compile. Optional fields left nil compile
	// to the runtime's "no limit of this kind" zero values.
	Authority gen.Authority

	// Capabilities is the resolved catalog: one entry per capability the mandate
	// grants, already attenuated to the authority's subset by the service. The
	// compiler scopes namespaces, synthesizes allow rules, and wires grants from
	// it, and rejects any authority clause that references a capability absent here.
	Capabilities []Capability

	// Sources is the resolved evidence source grant list: one entry per
	// Authority.sources item, already resolved by the service from a name to
	// an instance of the organization. The compiler validates the list and
	// copies it into the signed mandate; it never resolves names itself.
	Sources []Source
}

// Source is one Authority.sources entry resolved to an instance.
type Source struct {
	// Name is the value the caller wrote ("gmail", "src_..."), for diagnostics.
	Name string
	// InstanceID is the resolved instance the grant names in the mandate.
	InstanceID string
	// Scope narrows the grant inside the instance.
	Scope source.Scope
}

// Capability is one granted ability resolved to runtime terms. The service builds
// it from a pinned capability revision (and, for a built-in, its provider
// descriptor); the compiler never resolves it itself.
type Capability struct {
	// Name is the public capability identity as it appears in an agent's grant
	// list and Authority.Capabilities ("email", "billing.refund"). It exists so a
	// diagnostic can name the capability the way the caller did.
	Name string

	// Namespace is the runtime capability namespace this contributes — the value
	// [shadway.Action.Capability] returns for its actions, "email" or "billing".
	// Several capabilities may share one namespace; the mandate scopes each
	// namespace once and binds one grant per namespace.
	Namespace string

	// Actions is the vocabulary this capability contributes as allow rules: a
	// built-in expands to its provider's whole vocabulary, a custom capability to
	// its single registered action. Empty is a service bug (a grantable capability
	// with nothing to allow) and the compiler rejects it.
	Actions []Action

	// CredentialRef is the opaque vault handle the grant carries for this
	// capability's namespace, resolved just-in-time at execution. Empty when the
	// capability needs no credential. Two capabilities sharing a namespace must
	// agree on it.
	CredentialRef string
}

// Action is one entry in a capability's vocabulary.
type Action struct {
	// Name is the fully namespaced action name, "email.send". Its namespace
	// segment must equal the owning [Capability.Namespace].
	Name string

	// SpendBearing marks an action that moves money: its allow rule requires a
	// declared amount_minor param, and omission is denied rather than read as zero
	// spend. It flows from the capability's amount authorization.
	SpendBearing bool
}

// Output is the compiler's product: the runtime artifacts plus the soft guidance
// the service persists alongside them.
type Output struct {
	// Mandate is the UNSIGNED mandate. The service signs it (Sign is I/O against a
	// key) and pins the signed document; the compiler guarantees only that these
	// bytes are well-formed authority — it calls [shadway.Mandate.Validate] before
	// returning, so a signable value never reaches the signer malformed.
	Mandate shadway.Mandate

	// Task carries the same unsigned mandate and the grants that route its actions.
	// The service replaces Task.Mandate with the signed copy after signing.
	Task agent.Task

	// Guidance is the soft, prompt-only guidance, echoed through for the service to
	// store. It is authority-free by construction.
	Guidance []string
}

// Compile turns a resolved [Input] into runtime artifacts. It is the single
// definition of what a public authority means to the runtime. On any malformed or
// internally inconsistent authority it returns an [*Error] tagged with the
// offending request field, so the service can answer 400 with a precise param and
// never sign policy it could not fully honor.
func Compile(in Input) (Output, error) {
	if len(in.Capabilities) == 0 {
		return Output{}, &Error{Code: CodeInvalidRequest, Msg: "a mandate must grant at least one capability"}
	}

	namespaces, err := resolveNamespaces(in.Capabilities)
	if err != nil {
		return Output{}, err
	}

	allow, err := compileAllowRules(in.Capabilities, in.Authority.Rules)
	if err != nil {
		return Output{}, err
	}

	limits, escalation, err := compileLimits(in.Authority, namespaces.order, len(in.Sources) > 0)
	if err != nil {
		return Output{}, err
	}

	success, err := compileSuccess(in.Authority.SuccessCriteria)
	if err != nil {
		return Output{}, err
	}

	approvals, err := compileApprovalRouting(in.Authority)
	if err != nil {
		return Output{}, err
	}
	if escalation.Autonomy, err = compileAutonomy(in.Authority, namespaces.order); err != nil {
		return Output{}, err
	}

	grants, err := compileGrants(in.Capabilities)
	if err != nil {
		return Output{}, err
	}

	sources, sourceGrants, err := compileSources(in.Sources)
	if err != nil {
		return Output{}, err
	}

	expiresAt := in.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = NeverExpires
	}

	mandate := shadway.Mandate{
		ID:           in.MandateID,
		Version:      in.Version,
		TaskID:       in.TaskID,
		Principal:    in.Principal,
		Subject:      in.Subject,
		Capabilities: namespaces.order,
		Sources:      sources,
		Allow:        allow,
		Limits:       limits,
		Escalation:   escalation,
		Approvals:    approvals,
		Prohibitions: derefStrings(in.Authority.ProhibitedActions),
		Reach:        compileReach(in.Authority.Reach),
		ExpiresAt:    expiresAt,
		Deadline:     in.Deadline,
		Success:      success,
		OnBoundary:   shadway.BoundaryPause,
	}

	// Defense in depth: the field mappings above are meant to produce only valid
	// authority, so a Validate failure here is a compiler bug, not bad input — we
	// surface it as an internal error rather than a 400 so it is never blamed on
	// the caller.
	if err := mandate.Validate(); err != nil {
		return Output{}, &Error{Code: CodeInternal, Msg: "compiled mandate failed validation: " + err.Error()}
	}

	return Output{
		Mandate: mandate,
		Task: agent.Task{
			ID: in.TaskID, Family: in.Family, Goal: in.Objective, Mandate: mandate,
			Grants: grants, SourceGrants: sourceGrants,
		},
		Guidance: in.Guidance,
	}, nil
}

// namespaceSet is the deduplicated set of runtime namespaces a mandate scopes,
// kept both as a lookup and in a stable sorted order — the order is signed, so it
// must not depend on catalog iteration.
type namespaceSet struct {
	has   map[string]struct{}
	order []string
}

func (n namespaceSet) contains(ns string) bool {
	_, ok := n.has[ns]
	return ok
}

// compileSources turns resolved source entries into the signed grant list and
// the task's binding list. Two entries resolving to one instance is a caller
// error, because the signed mandate carries one scope per instance.
func compileSources(in []Source) ([]shadway.SourceGrant, []shadway.SourceBinding, error) {
	if len(in) == 0 {
		return nil, nil, nil
	}
	seen := make(map[string]string, len(in))
	grants := make([]shadway.SourceGrant, 0, len(in))
	bindings := make([]shadway.SourceBinding, 0, len(in))
	for _, s := range in {
		if s.InstanceID == "" {
			return nil, nil, &Error{Code: CodeInternal, Msg: "source " + s.Name + " resolved to no instance"}
		}
		if prev, dup := seen[s.InstanceID]; dup {
			return nil, nil, paramErr("authority.sources",
				fmt.Sprintf("%q and %q name the same source %s", prev, s.Name, s.InstanceID))
		}
		seen[s.InstanceID] = s.Name
		grants = append(grants, shadway.SourceGrant{SourceInstanceID: s.InstanceID, Scope: s.Scope})
		bindings = append(bindings, shadway.SourceBinding{SourceInstanceID: s.InstanceID})
	}
	return grants, bindings, nil
}

// resolveNamespaces collects the distinct runtime namespaces the catalog grants,
// validating that every action's namespace segment matches its capability's — a
// mismatch means the service mis-assembled the catalog.
func resolveNamespaces(caps []Capability) (namespaceSet, error) {
	set := namespaceSet{has: make(map[string]struct{}, len(caps))}
	for _, c := range caps {
		if c.Namespace == "" {
			return namespaceSet{}, &Error{Code: CodeInternal, Msg: "capability " + c.Name + " has no namespace"}
		}
		if len(c.Actions) == 0 {
			return namespaceSet{}, &Error{Code: CodeInternal, Msg: "capability " + c.Name + " grants no actions"}
		}
		for _, a := range c.Actions {
			if (shadway.Action{Name: a.Name}).Capability() != c.Namespace {
				return namespaceSet{}, &Error{
					Code: CodeInternal,
					Msg:  "action " + a.Name + " is not in namespace " + c.Namespace,
				}
			}
		}
		if _, ok := set.has[c.Namespace]; !ok {
			set.has[c.Namespace] = struct{}{}
			set.order = append(set.order, c.Namespace)
		}
	}
	sort.Strings(set.order)
	return set, nil
}

// compileGrants wires one grant per namespace to the credential its capability
// carries. Capabilities sharing a namespace must agree on the credential; a
// conflict is a service assembly bug, not caller input.
func compileGrants(caps []Capability) ([]shadway.Grant, error) {
	refByNS := make(map[string]string, len(caps))
	var order []string
	for _, c := range caps {
		if existing, ok := refByNS[c.Namespace]; ok {
			if existing != c.CredentialRef {
				return nil, &Error{
					Code: CodeInternal,
					Msg:  "namespace " + c.Namespace + " has conflicting credential handles",
				}
			}
			continue
		}
		refByNS[c.Namespace] = c.CredentialRef
		order = append(order, c.Namespace)
	}
	sort.Strings(order)
	grants := make([]shadway.Grant, 0, len(order))
	for _, ns := range order {
		grants = append(grants, shadway.Grant{Capability: ns, CredentialRef: refByNS[ns]})
	}
	return grants, nil
}

func derefStrings(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

// compileReach carries the authority's reach into the signed mandate in a
// stable order, since the order is signed.
func compileReach(r *gen.Reach) *shadway.Reach {
	if r == nil {
		return nil
	}
	apps := slices.Clone(r.Apps)
	effects := make([]string, 0, len(r.Effects))
	for _, e := range r.Effects {
		effects = append(effects, string(e))
	}
	slices.Sort(apps)
	slices.Sort(effects)
	return &shadway.Reach{Apps: slices.Compact(apps), Effects: slices.Compact(effects)}
}
