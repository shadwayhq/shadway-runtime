package shadway

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/shadwayhq/shadway-runtime/source"
)

// SourceGrant is one evidence source instance a mandate may retrieve from,
// narrowed to Scope. It is part of the signed authority: the retrieval gateway
// checks every search and fetch against it. An empty Scope grants the whole
// instance, bounded by the instance's own ceiling.
type SourceGrant struct {
	SourceInstanceID string       `json:"source_instance_id"`
	Scope            source.Scope `json:"scope,omitzero"`
}

// Mandate is the signed, versioned grant of authority that governs one task. It
// is the thesis of Shadway: authority written precisely enough that a pure
// function can enforce it. Everything the agent is permitted to do — and every
// boundary at which it must stop and ask — is here, not in a prompt. A prompt
// can be argued with; a mandate is checked.
//
// A Mandate is immutable once signed. Changing authority means issuing a new
// Version (the store is append-only); the gateway always evaluates against the
// version pinned on the action's [Decision], so a later revision can never
// retroactively re-authorize a past action.
//
// The field set is the locked schema from the beta plan (§2.1). Signature covers
// the canonical bytes of every other field (see [Mandate.SigningBytes]); verify
// before trusting.
type Mandate struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	TaskID  string `json:"task_id"`

	// Principal is who granted the authority (the user). Subject is what/where it
	// applies — the counterparty or scope, e.g. a specific merchant or provider.
	// Together they answer "who authorized this agent to act against whom."
	Principal string `json:"principal"`
	Subject   string `json:"subject"`

	// Capabilities, when non-empty, scopes the mandate to the named action
	// namespaces (see [Action.Capability]): an action whose namespace is not
	// listed is denied ("no_capability") before any rule is consulted. The scope
	// is part of the signed authority, and it is what keeps an over-broad or
	// mis-authored allow rule from reaching into a world the principal never
	// granted — a browser-only mandate cannot send email or place calls,
	// whatever its rules happen to match.
	//
	// Empty means the mandate is not capability-scoped and rules alone govern.
	// That mode exists for mandates whose action vocabulary predates namespacing;
	// issuers SHOULD scope every new mandate.
	Capabilities []string `json:"capabilities,omitempty"`

	// Sources is the set of evidence source instances the mandate may search
	// and fetch from, each with the scope the principal granted inside it. It
	// is signed authority: the retrieval gateway denies any retrieval against
	// an instance not listed here ("no_source") and any request outside a
	// listed instance's scope ("scope_exceeded"). Empty means the mandate may
	// retrieve from no source. Sources never widen what the connection behind
	// an instance permits; effective visibility is the intersection.
	Sources []SourceGrant `json:"sources,omitempty"`

	// Allow and Deny are matched by the gateway in that priority: an action must
	// match an Allow to proceed, and any matching Deny overrides all Allows.
	Allow []Rule `json:"allow"`
	Deny  []Rule `json:"deny"`

	// Limits are quantitative ceilings (spend, action counts, per-capability
	// temporal windows) enforced after an action clears allow/deny.
	Limits Limits `json:"limits"`

	// Escalation declares conditions that force an otherwise-allowed action to
	// Pause for a human (see [Escalation]) — the "ask before X" layer, distinct
	// from the hard limits above. Zero value escalates nothing.
	Escalation Escalation `json:"escalation,omitzero"`

	// Recovery maps classified failures to bounded, declarable responses. It is
	// signed authority policy and never selected by the model. The zero value
	// uses SDK safe defaults derived from action effect and verification state.
	Recovery RecoveryPolicy `json:"recovery,omitzero"`

	// Approvals routes the asks this mandate raises: who decides, who backs
	// them up, and what happens when nobody answers (see [ApprovalRouting]).
	// The zero value routes nothing and leaves every pause as it was.
	Approvals ApprovalRouting `json:"approvals,omitzero"`

	// Prohibitions are action names the task family forbids outright — the
	// "never, under any circumstances" layer. Each entry is matched exactly against
	// [Action.Name] (e.g. "change_password") and, unlike a Deny rule, ignores
	// params: a prohibition bans the action in every form. The gateway evaluates
	// them before allow and deny (see the gateway package), so a prohibited action
	// is denied even if an over-broad or mis-authored allow rule would otherwise
	// sweep it in — no allow can re-enable a prohibition. Denials here carry the
	// distinct reason "matched_prohibition" for audit.
	Prohibitions []string `json:"prohibitions,omitempty"`

	// Reach, when set, bounds every change the task makes in a connected app,
	// whether through an action or an app's own tool: the app must be one of
	// Apps and the kind of change one of Effects. It is computed by the
	// runtime at Start (the workspace's connected apps, narrowed by the
	// person and, only ever narrowed, by the model), never taken from the
	// objective, so an instruction hidden in a document the task reads cannot
	// widen it. Nil leaves app changes to the rules above alone.
	Reach *Reach `json:"reach,omitempty"`

	// ExpiresAt is the AUTHORITY cutoff: after it the gateway denies everything
	// (checked first, ahead of every rule). It answers "until when may the agent
	// act", never "by when must the work be done".
	ExpiresAt time.Time `json:"expires_at"`

	// Deadline is the OBJECTIVE's due date — by when the work is meant to be
	// finished — and is deliberately distinct from ExpiresAt, the authority
	// cutoff. The two answer different questions and can fall in either order: a
	// mandate may still authorize action past its deadline (you can keep trying),
	// or expire before it (you may no longer act though the goal is still due).
	// Deadline is informational to the planner (surfaced in the compiled prompt so
	// it can prioritize and, near the line, choose to escalate); the gateway never
	// reads it and never denies on it — turning a missed deadline into a hard stop
	// is a policy the mandate expresses through rules or boundaries, not here. It
	// rides in the signed bytes like every other field so neither the model nor a
	// tamperer can move the goalposts the planner is told to hit.
	Deadline time.Time `json:"deadline,omitzero"`

	// Success, when non-empty, is the machine-checkable definition of "the goal was
	// achieved": the objective's acceptance test, expressed as bounds on the task's
	// VERIFIED world facts (see [Constraint], reused here — one value-bound
	// vocabulary governs both an action's params and a goal's outcome). It exists so
	// a planner's DirectiveDone is not taken on faith: at completion the loop
	// cross-checks these criteria against verified world state, and a "done" whose
	// criteria are unmet is recorded as a discrepancy and refused rather than booked
	// as success (see the agent package). A criterion is met only by a fact that is
	// present, VERIFIED — not merely asserted — and within bound; that verification
	// requirement is the same asserted-vs-confirmed discipline the ledger draws.
	// Empty means the task carries no machine-checkable test and DirectiveDone is
	// trusted as before, so existing mandates are unaffected.
	Success []Constraint `json:"success,omitempty"`

	// OnBoundary chooses what happens when an action is neither cleanly allowed
	// nor cleanly denied but lands on a declared boundary: Pause (ask a human) or
	// Deny (hard block). This is how a mandate encodes "when unsure, ask."
	OnBoundary Boundary `json:"on_boundary"`

	// KeyID and Signature make the mandate tamper-evident. KeyID selects the
	// verifying key; Signature is over SigningBytes.
	KeyID     string `json:"key_id,omitempty"`
	Signature []byte `json:"signature,omitempty"`
}

// Boundary is the mandate's chosen response at a declared boundary condition.
type Boundary int

const (
	// BoundaryPause escalates to the approval path. The safe, product-aligned
	// default: turn ambiguity into a human decision, not an autonomous guess.
	BoundaryPause Boundary = iota
	// BoundaryReject hard-blocks at the boundary with no escalation.
	BoundaryReject
)

// Rule matches an [Action]. A zero Params map matches any params for the named
// action; present keys must equal the action's corresponding params. Match
// semantics are intentionally exact and boring — a policy engine that is
// surprising is a policy engine that is wrong.
type Rule struct {
	// ID is a stable identifier written to the ledger when this rule decides.
	ID string `json:"id"`
	// Action is the [Action.Name] this rule applies to. Empty matches any name
	// (use sparingly; prefer explicit).
	Action string `json:"action,omitempty"`
	// Params, when non-empty, are equality constraints on [Action.Params].
	Params map[string]any `json:"params,omitempty"`
	// Constraints, when non-empty, bound params beyond equality (ranges, closed
	// sets). Every constraint must be satisfied by a param PRESENT on the action;
	// an absent param never satisfies a constraint, so the rule simply does not
	// match — fail-closed, the model cannot slip past a bound by omitting the
	// value it binds.
	Constraints []Constraint `json:"constraints,omitempty"`
	// SpendBearing marks an allow rule whose actions move money. For such a rule
	// the gateway requires the action to DECLARE a numeric "amount_minor" param;
	// omission is denied ("undeclared_spend"), never read as zero spend. Without
	// this, whether the spend cap applies would be decided by the model's choice
	// to include the param — the model supplying its own authorization fact, the
	// exact confused-deputy failure the gateway exists to prevent.
	SpendBearing bool `json:"spend_bearing,omitempty"`
}

// Constraint bounds a single value against a closed set of operators: value-level
// authorization ("accept offers only between X and Y", "destination in the
// approved list") — deliberately not an expression language, because a policy
// vocabulary you can enumerate is one you can audit. All operators given must
// hold simultaneously.
//
// It is the one value-bound vocabulary the SDK governs with, reused in two
// places: the gateway bounds an [Action]'s params with Constraints riding on a
// [Rule] (so they sit inside the mandate's signed bytes), and [Mandate.Success]
// bounds a task's verified world facts with the same type. What differs is the
// substrate [Key] names and who checks presence — the gateway against a present
// param, success-checking against a present, verified fact — but the value test
// itself ([Constraint.Satisfies]) is a single definition shared by both, so they
// can never drift.
type Constraint struct {
	// Key names the value this constraint governs: an [Action.Params] entry when
	// it rides a [Rule], a [Mandate.Success] world-fact key otherwise. In both
	// uses the value must be present; absence is a non-match, never a pass —
	// checked at the call site, ahead of [Constraint.Satisfies].
	Key string `json:"key"`
	// Min and Max, when set, bound a numeric value inclusively. A non-numeric
	// value cannot satisfy a numeric bound (non-match, fail-closed).
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
	// OneOf, when non-empty, is the closed set of admissible values, compared by
	// equality. Author values as they arrive after JSON decoding: numbers carry
	// as float64, whether a param off the wire or a fact reloaded from the store.
	OneOf []any `json:"one_of,omitempty"`
}

// Satisfies reports whether a present value meets every operator this constraint
// sets. It is the single definition of value-level satisfaction, shared by the
// gateway (bounding an action's params) and success-criteria checking (bounding
// verified world facts) so the two can never diverge.
//
// Presence is the CALLER's concern: Satisfies judges a value it is handed;
// whether the param or fact exists at all is decided at each call site, fail-
// closed on absence. A numeric bound over a non-numeric value is a non-match,
// not an error — the safe reading of a value the constraint cannot judge. An
// operator-less constraint is satisfied by any present value (its only assertion
// is presence, enforced by the caller).
func (c Constraint) Satisfies(v any) bool {
	if c.Min != nil || c.Max != nil {
		if c.Min != nil && (math.IsNaN(*c.Min) || math.IsInf(*c.Min, 0)) {
			return false
		}
		if c.Max != nil && (math.IsNaN(*c.Max) || math.IsInf(*c.Max, 0)) {
			return false
		}
		n, ok := asNumber(v)
		if !ok {
			return false
		}
		if c.Min != nil && n < *c.Min {
			return false
		}
		if c.Max != nil && n > *c.Max {
			return false
		}
	}
	if len(c.OneOf) > 0 {
		for _, candidate := range c.OneOf {
			if reflect.DeepEqual(candidate, v) {
				return true
			}
		}
		return false
	}
	return true
}

// asNumber widens the numeric types a value arrives as (float64 from JSON
// decoding, int/int64 from in-process callers) to a comparable float64.
func asNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		f := float64(n)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// Limits are quantitative ceilings evaluated after allow/deny. A zero value
// means "no limit of this kind."
type Limits struct {
	// MaxSpendMinor caps cumulative authorized spend in the smallest currency
	// unit (cents). The gateway reads a per-action amount from Action.Params and
	// the running total from task state (supplied by the caller).
	MaxSpendMinor int64 `json:"max_spend_minor,omitempty"`
	// MaxActions caps how many CONSEQUENTIAL actions the agent may take under this
	// mandate — actions whose Effect is write or irreversible (see
	// [ActionEffect.Consequential]). Read actions do not draw on this budget; they
	// have their own, far more generous MaxReadActions. Separating the two is the
	// whole point: an investigation reads widely and acts rarely, and a shared
	// counter would let a burst of harmless reads exhaust the scarce authority to
	// act, or force the author to inflate the action cap and lose the real ceiling
	// on consequence. An unclassified (legacy zero-Effect) action counts here, so
	// the stricter budget is the fail-closed default.
	MaxActions int `json:"max_actions,omitempty"`
	// MaxReadActions caps how many READ actions (Effect == [EffectRead]) the agent
	// may take — planner-facing reads like mailbox.search or research.read. Zero
	// means no read-specific ceiling; reads are then bounded only by the mandate's
	// other limits (spend, expiry, per-capability rate). This is distinct from
	// MaxRetrievals below, which counts resolver retrievals against the evidence
	// substrate, not planner-facing read actions.
	MaxReadActions int `json:"max_read_actions,omitempty"`
	// MaxRetrievals caps how many retrievals (searches and fetches) the resolver
	// may run against the mandate's evidence sources over the mandate's life. It is
	// enforced by the retrieval gateway, not this action gateway, because a
	// retrieval is not an [Action]. Zero means no retrieval-count ceiling.
	MaxRetrievals int `json:"max_retrievals,omitempty"`
	// MaxRetrievalSpendNanoUSD caps cumulative retrieval cost in nano-USD (vendor
	// search/fetch charges), enforced by the retrieval gateway. It is kept apart
	// from MaxSpendMinor — retrieval spend buys evidence, action spend moves the
	// principal's money, and conflating them would let read costs eat the action
	// budget or the reverse. Zero means no retrieval-spend ceiling.
	MaxRetrievalSpendNanoUSD int64 `json:"max_retrieval_spend_nano_usd,omitempty"`
	// PerCapability, when non-empty, adds ceilings scoped to a single capability
	// namespace (see [CapabilityLimit]): temporal windows and per-capability
	// counts that the mandate-wide ceilings above cannot express ("no calls
	// outside 9–5", "≤ 5 calls per day"). The mandate-wide limits apply to every
	// action; these apply only within their named capability.
	PerCapability []CapabilityLimit `json:"per_capability,omitempty"`
}

// ForCapability returns the per-capability limit for a namespace, if one is
// declared. Linear scan: the set is small and authored by hand, and a slice
// (not a map) keeps iteration order — and therefore the mandate's signed bytes —
// stable.
func (l Limits) ForCapability(capability string) (CapabilityLimit, bool) {
	if capability == "" {
		return CapabilityLimit{}, false
	}
	for _, cl := range l.PerCapability {
		if cl.Capability == capability {
			return cl, true
		}
	}
	return CapabilityLimit{}, false
}

// CapabilityLimit bounds actions in ONE capability namespace beyond the
// mandate-wide [Limits]. It is where temporal authority lives: "phone calls only
// during business hours", "at most N emails a day". These are structural bounds —
// a violation is a hard denial, so the planner reschedules (sleeps until the
// window opens, or waits out the rate window) rather than a human being asked to
// approve an off-hours or over-rate action; escalation, not a temporal cap, is
// the "ask a human" tool (see [Escalation]).
//
// Per-COUNTERPARTY scoping ("≤ N per supplier per day") waits on first-class
// counterparty state (Phase 8); v1 scopes per capability only.
type CapabilityLimit struct {
	// Capability is the namespace this governs ("phone", "email"), matched against
	// [Action.Capability]. An empty capability governs nothing.
	Capability string `json:"capability"`
	// MaxActions, when > 0, caps authorized actions in this capability over the
	// mandate's life — distinct from the mandate-wide Limits.MaxActions, which
	// counts every action regardless of capability.
	MaxActions int `json:"max_actions,omitempty"`
	// MaxPerWindow together with Window, when both > 0, is a rolling-window rate
	// limit: at most MaxPerWindow authorized actions in this capability within any
	// Window ending at the evaluation time. Either alone is inert (a rate needs
	// both a count and a period).
	MaxPerWindow int `json:"max_per_window,omitempty"`
	// Window serializes as time.Duration's default integer nanoseconds. That
	// encoding is part of the signed document (see SigningBytes), so changing it
	// to a unit-suffixed field is a signature-breaking migration, not a rename.
	Window time.Duration `json:"window,omitempty"`
	// Quiet, when set, restricts WHEN actions in this capability may run to an
	// allowed wall-clock window; an action outside it is denied ("outside_quiet_hours").
	Quiet *QuietHours `json:"quiet,omitempty"`
}

// QuietHours is an allowed wall-clock window for a capability's actions. It is
// evaluated in the explicitly signed [QuietHours.TimeZone], independent of the
// host process timezone. IANA location rules make daylight-saving transitions
// part of the policy rather than an ambient deployment detail.
type QuietHours struct {
	// StartMinute and EndMinute bound the ALLOWED window as minutes since local
	// midnight, half-open [Start, End). When Start > End the window wraps past
	// midnight (1320..360 allows 22:00–06:00). Equal Start and End allow nothing —
	// an all-day quiet period, i.e. the capability is parked.
	StartMinute int `json:"start_minute"`
	EndMinute   int `json:"end_minute"`
	// TimeZone is the IANA timezone in which the window is interpreted (for
	// example "America/New_York"). It is explicit signed policy, not ambient
	// process configuration: the same mandate therefore means the same thing on
	// a developer laptop and a UTC production container, including DST changes.
	TimeZone string `json:"time_zone,omitempty"`
	// Days, when non-empty, are the weekdays on which the window restriction
	// applies. On any other day the capability is unrestricted — the window is not
	// consulted and every time is allowed. Empty means the window applies every
	// day. This is the days-the-restriction-applies reading: a Monday–Friday value
	// leaves weekends free, rather than confining all activity to Monday–Friday.
	Days []time.Weekday `json:"days,omitempty"`
}

// Allows reports whether t falls inside the allowed window.
func (q QuietHours) Allows(t time.Time) bool {
	if q.TimeZone != "" {
		loc, err := time.LoadLocation(q.TimeZone)
		if err != nil {
			return false
		}
		t = t.In(loc)
	}
	return q.allowsLocal(t)
}

// allowsLocal evaluates a time already converted into the policy timezone.
func (q QuietHours) allowsLocal(t time.Time) bool {
	mins := t.Hour()*60 + t.Minute()
	day := t.Weekday()
	// For a wrapped window, the after-midnight segment belongs to the day on
	// which the window opened: "Monday 22:00–06:00" includes Tuesday at 02:00.
	if q.StartMinute > q.EndMinute && mins < q.EndMinute {
		day = (day + 6) % 7
	}
	// Days lists the weekdays the window restriction applies to; on any other day
	// the capability is unrestricted, so the window is not consulted and the time
	// is allowed. A wrapped window's after-midnight hours are judged by the day it
	// opened (see the day shift above), so a Monday-only overnight window still
	// governs the small hours of Tuesday.
	if len(q.Days) > 0 && !slices.Contains(q.Days, day) {
		return true
	}
	if q.StartMinute <= q.EndMinute {
		return mins >= q.StartMinute && mins < q.EndMinute
	}
	// Wrapped window (spans midnight): allowed at/after Start OR before End.
	return mins >= q.StartMinute || mins < q.EndMinute
}

// NextAllowed returns the first instant at or after t that falls within the
// allowed window. The search is bounded to eight days: every valid weekly
// schedule either opens within that horizon or never opens. It is used to make
// a structural quiet-hours denial actionable without asking a planner to infer
// timezone and weekday arithmetic from a reason string.
func (q QuietHours) NextAllowed(t time.Time) (time.Time, bool) {
	loc := t.Location()
	if q.TimeZone != "" {
		var err error
		loc, err = time.LoadLocation(q.TimeZone)
		if err != nil {
			return time.Time{}, false
		}
	}
	candidate := t.In(loc)
	if q.allowsLocal(candidate) {
		return candidate, true
	}
	// Move to the next wall-clock minute. QuietHours has minute resolution, so
	// retaining seconds would return a needlessly late retry time.
	candidate = candidate.Truncate(time.Minute).Add(time.Minute)
	for range 8 * 24 * 60 {
		if q.allowsLocal(candidate) {
			return candidate, true
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, false
}

// Escalation declares conditions that force an otherwise-allowed action to Pause
// — "ask a human first" — independent of the allow/deny rules. It is the mandate
// naming the moments it wants a person in the loop even when the action is
// technically permitted: a spend larger than routine, or a run that has begun to
// flail. Deliberately a small set of DECLARED conditions, not a rule language
// (the DSL is explicitly resisted). Because its whole purpose is human
// involvement, an escalation Pauses regardless of OnBoundary — unlike the spend
// CAP, which a mandate may choose to Reject. Counterparty-dispute escalation
// waits on first-class counterparty state (Phase 8). A zero Escalation escalates
// nothing.
type Escalation struct {
	// SpendAboveMinor, when > 0, escalates any action whose declared spend, added
	// to spend so far, would exceed this SOFT threshold — while still under the hard
	// MaxSpendMinor cap. The cap is the wall; this is the "check with me first" line
	// well inside it.
	SpendAboveMinor int64 `json:"spend_above_minor,omitempty"`
	// ConsecutiveFailures, when > 0, escalates the next action once this many
	// authorized actions have failed in a row: the run is not making progress and a
	// human should look before it keeps trying. The caller resets the run on any
	// success.
	ConsecutiveFailures int `json:"consecutive_failures,omitempty"`
	// RequireApproval names actions that always pause for one exact-action
	// approval, however routine they are otherwise: the principal saying "you
	// may do this, but ask me each time". It is declared authority, signed with
	// the rest of the mandate — deliberately not derived from any property of the
	// action itself, because how consequential an action is and whether THIS
	// principal delegated it autonomously are different questions, and only the
	// mandate answers the second. Another mandate may run the same action
	// unattended.
	RequireApproval []string `json:"require_approval,omitempty"`
	// Autonomy are the principal's signed sentence rules (see [AutonomyRule]).
	// An ask rule makes a matching action pause; a run rule lifts a matching
	// action's RequireApproval entry and nothing else. Ask wins over run.
	Autonomy []AutonomyRule `json:"autonomy,omitempty"`
}

// SigningBytes returns the canonical byte representation the [Signer] signs and
// verifies. Signature and KeyID are excluded so the value is stable before and
// after signing. Determinism matters: signer and verifier must serialize the
// same bytes, so this is the single source of that encoding.
func (m Mandate) SigningBytes() ([]byte, error) {
	unsigned := m
	unsigned.Signature = nil
	unsigned.KeyID = ""
	// encoding/json sorts struct fields by declaration order and map keys
	// lexicographically, which is deterministic for a fixed struct shape.
	return json.Marshal(unsigned)
}

// Validate rejects malformed policy before it can be signed as authority.
// Runtime enforcement remains fail-closed, but issuance is the right place to
// distinguish an intentional zero value from a typo that would otherwise make
// a limit inert or cause two clauses to shadow one another.
// Reach is the apps a task may change and the kinds of change it may make
// in them. The kinds are the connector effect types: read, create, modify,
// delete, send, commit_money, change_access, agree.
type Reach struct {
	Apps    []string `json:"apps"`
	Effects []string `json:"effects"`
}

// Allows reports whether a change of kind effect in app is within reach.
func (r *Reach) Allows(app, effect string) bool {
	if r == nil {
		return true
	}
	return slices.Contains(r.Apps, app) && slices.Contains(r.Effects, effect)
}

func (m Mandate) Validate() error {
	if m.Reach != nil {
		for _, s := range append(slices.Clone(m.Reach.Apps), m.Reach.Effects...) {
			if strings.TrimSpace(s) == "" {
				return fmt.Errorf("mandate: reach names an empty app or effect")
			}
		}
	}
	if err := m.Recovery.Validate(); err != nil {
		return fmt.Errorf("mandate: %w", err)
	}
	if err := m.Approvals.Validate(); err != nil {
		return fmt.Errorf("mandate: approvals: %w", err)
	}
	if m.Limits.MaxSpendMinor < 0 {
		return fmt.Errorf("mandate: max spend must be non-negative")
	}
	if m.Limits.MaxActions < 0 {
		return fmt.Errorf("mandate: max actions must be non-negative")
	}
	if m.Limits.MaxReadActions < 0 {
		return fmt.Errorf("mandate: max read actions must be non-negative")
	}
	if m.Limits.MaxRetrievals < 0 {
		return fmt.Errorf("mandate: max retrievals must be non-negative")
	}
	if m.Limits.MaxRetrievalSpendNanoUSD < 0 {
		return fmt.Errorf("mandate: max retrieval spend must be non-negative")
	}
	if m.Escalation.SpendAboveMinor < 0 {
		return fmt.Errorf("mandate: spend escalation threshold must be non-negative")
	}
	if m.Escalation.ConsecutiveFailures < 0 {
		return fmt.Errorf("mandate: consecutive-failure threshold must be non-negative")
	}
	if m.Limits.MaxSpendMinor > 0 && m.Escalation.SpendAboveMinor >= m.Limits.MaxSpendMinor {
		return fmt.Errorf("mandate: spend escalation threshold must be below the hard spend limit")
	}
	seenApproval := make(map[string]struct{}, len(m.Escalation.RequireApproval))
	for _, name := range m.Escalation.RequireApproval {
		capability, _, ok := splitActionName(name)
		if !ok {
			return fmt.Errorf("mandate: approval-required action %q is not a capability.verb name", name)
		}
		if _, duplicate := seenApproval[name]; duplicate {
			return fmt.Errorf("mandate: approval-required action %q listed twice", name)
		}
		seenApproval[name] = struct{}{}
		// Under a scoped mandate, requiring approval for an action the mandate
		// cannot authorize at all is a contradiction worth refusing at issuance:
		// the gateway would deny it at step 2 and the clause would be inert.
		if len(m.Capabilities) > 0 && !slices.Contains(m.Capabilities, capability) {
			return fmt.Errorf("mandate: approval-required action %q is outside the granted capabilities", name)
		}
	}

	if err := validateAutonomy(m.Escalation.Autonomy, m.Capabilities); err != nil {
		return fmt.Errorf("mandate: %w", err)
	}

	if err := validateConstraints("success", m.Success); err != nil {
		return err
	}
	for i, r := range m.Allow {
		if err := validateConstraints(fmt.Sprintf("allow rule %d", i), r.Constraints); err != nil {
			return err
		}
	}
	for i, r := range m.Deny {
		if err := validateConstraints(fmt.Sprintf("deny rule %d", i), r.Constraints); err != nil {
			return err
		}
	}

	seenCapabilities := make(map[string]struct{}, len(m.Limits.PerCapability))
	for i, cl := range m.Limits.PerCapability {
		if cl.Capability == "" {
			return fmt.Errorf("mandate: capability limit %d has an empty capability", i)
		}
		if _, duplicate := seenCapabilities[cl.Capability]; duplicate {
			return fmt.Errorf("mandate: duplicate limit for capability %q", cl.Capability)
		}
		seenCapabilities[cl.Capability] = struct{}{}
		if cl.MaxActions < 0 || cl.MaxPerWindow < 0 || cl.Window < 0 {
			return fmt.Errorf("mandate: capability %q limits must be non-negative", cl.Capability)
		}
		if (cl.MaxPerWindow == 0) != (cl.Window == 0) {
			return fmt.Errorf("mandate: capability %q rate requires both max_per_window and window", cl.Capability)
		}
		if cl.MaxActions == 0 && cl.MaxPerWindow == 0 && cl.Quiet == nil {
			return fmt.Errorf("mandate: capability %q limit declares no ceiling", cl.Capability)
		}
		if cl.Quiet != nil {
			if err := cl.Quiet.validate(); err != nil {
				return fmt.Errorf("mandate: capability %q quiet hours: %w", cl.Capability, err)
			}
		}
	}

	seenSources := make(map[string]struct{}, len(m.Sources))
	for i, g := range m.Sources {
		if g.SourceInstanceID == "" {
			return fmt.Errorf("mandate: source grant %d has an empty source instance id", i)
		}
		if _, duplicate := seenSources[g.SourceInstanceID]; duplicate {
			return fmt.Errorf("mandate: duplicate source grant for %q", g.SourceInstanceID)
		}
		seenSources[g.SourceInstanceID] = struct{}{}
	}
	return nil
}

func validateConstraints(scope string, constraints []Constraint) error {
	seen := make(map[string]struct{}, len(constraints))
	for i, c := range constraints {
		if c.Key == "" {
			return fmt.Errorf("mandate: %s constraint %d has an empty key", scope, i)
		}
		if _, duplicate := seen[c.Key]; duplicate {
			return fmt.Errorf("mandate: %s has duplicate constraint key %q", scope, c.Key)
		}
		seen[c.Key] = struct{}{}
		if c.Min != nil && (math.IsNaN(*c.Min) || math.IsInf(*c.Min, 0)) {
			return fmt.Errorf("mandate: %s constraint %q has a non-finite minimum", scope, c.Key)
		}
		if c.Max != nil && (math.IsNaN(*c.Max) || math.IsInf(*c.Max, 0)) {
			return fmt.Errorf("mandate: %s constraint %q has a non-finite maximum", scope, c.Key)
		}
		if c.Min != nil && c.Max != nil && *c.Min > *c.Max {
			return fmt.Errorf("mandate: %s constraint %q has min greater than max", scope, c.Key)
		}
	}
	return nil
}

func (q QuietHours) validate() error {
	if q.StartMinute < 0 || q.StartMinute >= 24*60 {
		return fmt.Errorf("start_minute must be in [0, 1440)")
	}
	if q.EndMinute < 0 || q.EndMinute > 24*60 {
		return fmt.Errorf("end_minute must be in [0, 1440]")
	}
	if q.TimeZone == "" {
		return fmt.Errorf("time_zone is required")
	}
	if _, err := time.LoadLocation(q.TimeZone); err != nil {
		return fmt.Errorf("invalid time_zone %q: %w", q.TimeZone, err)
	}
	seenDays := make(map[time.Weekday]struct{}, len(q.Days))
	for _, day := range q.Days {
		if day < time.Sunday || day > time.Saturday {
			return fmt.Errorf("invalid weekday %d", day)
		}
		if _, duplicate := seenDays[day]; duplicate {
			return fmt.Errorf("duplicate weekday %s", day)
		}
		seenDays[day] = struct{}{}
	}
	return nil
}

// Expired reports whether the mandate is past its expiry as of now. The gateway
// checks this first — an expired mandate authorizes nothing, regardless of its
// allow rules. now is passed in (from an injected [Clock]) to keep callers
// deterministic under replay and testable without real time.
func (m Mandate) Expired(now time.Time) bool {
	return !now.Before(m.ExpiresAt)
}

// Sign seals a mandate. It signs the canonical bytes (see [Mandate.SigningBytes])
// with the injected [Signer] and returns a COPY carrying the resulting Signature
// and KeyID; it never mutates its argument.
//
// Signing is the final act of issuing a mandate: the value passed in must already
// hold its complete authority — every allow/deny rule, every limit, its Version
// and ExpiresAt — because the signature covers exactly those bytes and nothing
// added afterward. Changing authority is never an edit to a signed mandate; it is
// a new mandate with an incremented Version, signed afresh (the store is
// append-only for this reason).
func (m Mandate) Sign(s Signer) (Mandate, error) {
	m, err := m.canonical()
	if err != nil {
		return Mandate{}, err
	}
	if err := m.Validate(); err != nil {
		return Mandate{}, err
	}
	payload, err := m.SigningBytes()
	if err != nil {
		return Mandate{}, fmt.Errorf("mandate: canonicalize for signing: %w", err)
	}
	sig, keyID, err := s.Sign(payload)
	if err != nil {
		return Mandate{}, fmt.Errorf("mandate: sign: %w", err)
	}
	signed := m
	signed.Signature = sig
	signed.KeyID = keyID
	return signed, nil
}

// canonical returns the mandate as it reads back from storage. JSON does not
// keep the difference between a nil and an empty slice, and omitzero then drops
// a struct whose only content was an empty slice: an Escalation holding an
// empty RequireApproval signs as "escalation":{} but reads back as absent. A
// mandate signed in its pre-storage form would fail Verify on its first load,
// so Sign signs the form Verify will see.
func (m Mandate) canonical() (Mandate, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return Mandate{}, fmt.Errorf("mandate: canonicalize: %w", err)
	}
	var out Mandate
	if err := json.Unmarshal(raw, &out); err != nil {
		return Mandate{}, fmt.Errorf("mandate: canonicalize: %w", err)
	}
	return out, nil
}

// Verify is the trust gate. It returns nil only when a signature is present and
// the injected [Signer] confirms it over the mandate's canonical bytes under the
// key named by KeyID. A mandate that fails Verify carries NO authority and must
// be refused by whoever loaded it — the mandate store on read, or the harness
// before it hands a mandate to the gateway.
//
// Authentication and authorization are deliberately separate steps, in that
// order: Verify proves the document is genuine and untampered; only then does the
// pure [gateway] decide what that genuine document permits. The gateway assumes an
// already-verified mandate and never re-checks the signature.
//
// On KeyID: [Mandate.SigningBytes] excludes both Signature and KeyID, so the
// KeyID field is not itself covered by the signature. That is safe because the
// Signer — its registry of keys it will actually verify under — is the trust
// anchor, not a self-asserted field on the document. A mandate naming an unknown
// key fails here; a mandate naming a known key could only have been produced by
// that key's private half. Swapping KeyID to a different trusted key does not
// forge authority, because the existing signature will not verify under the other
// key.
func (m Mandate) Verify(s Signer) error {
	if len(m.Signature) == 0 {
		return fmt.Errorf("mandate: unsigned")
	}
	if err := m.Validate(); err != nil {
		return fmt.Errorf("mandate: invalid: %w", err)
	}
	payload, err := m.SigningBytes()
	if err != nil {
		return fmt.Errorf("mandate: canonicalize for verification: %w", err)
	}
	if err := s.Verify(payload, m.Signature, m.KeyID); err != nil {
		return fmt.Errorf("mandate: signature invalid: %w", err)
	}
	return nil
}
