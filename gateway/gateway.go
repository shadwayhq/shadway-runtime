// Package gateway is the deterministic policy engine at the center of Shadway:
// given a signed [shadway.Mandate], a proposed [shadway.Action], and the
// task's running state, it returns a [shadway.Decision] — and nothing else.
//
// It is pure by construction. No IO, no clock of its own (time is passed in), no
// randomness, no reading of mutable global state. The same inputs always produce
// the same decision. That is not an aesthetic preference: it is what lets the
// decision be replayed inside a durable workflow, audited from the ledger, and
// unit-tested exhaustively with hand-fed actions and zero mocks. If this
// function is ever tempted to do IO, the design is wrong — feed it the data
// instead.
//
// The evaluator runs its checks in a fixed order, each able to end the
// evaluation. The order is load-bearing and must not change:
//
//  1. expired     — an expired mandate authorizes nothing, whatever its rules say.
//  2. capability  — a capability-scoped mandate authorizes actions only inside its
//     declared namespaces. Checked before every rule so an over-broad
//     allow can never reach into a world (email, phone, money movement)
//     the principal never granted. An unscoped mandate skips this check.
//  3. prohibited  — an action named in the mandate's Prohibitions is categorically
//     forbidden and cannot be re-enabled by any allow rule. This is the
//     "never, under any circumstances" layer; it is checked before deny
//     and allow so an over-broad or buggy allow can never leak it.
//  4. deny        — an explicit deny overrides every allow.
//  5. allow       — with no matching allow, the answer is Deny. Default-closed.
//     A spend-bearing allow additionally requires the action to declare
//     a numeric amount_minor: omission is denied ("undeclared_spend"),
//     never read as zero spend.
//  6. information flow — confidential data cannot leave its audience, and a
//     consequential action influenced by unverified external data pauses for
//     one exact-action approval.
//  7. limits      — quantitative ceilings on an already-allowed action. The
//     mandate-wide action count is structural → hard Deny. Per-capability
//     temporal ceilings (quiet hours, per-capability count, rolling-window
//     rate) are likewise structural → hard Deny, so the planner reschedules
//     rather than a human being pestered off-hours. Spend over the hard cap is
//     a boundary → routed to step 8, because "a few cents over" is the kind of
//     judgment a human should make, not a silent block.
//  8. escalation  — a clean-allow action that trips a DECLARED escalation
//     condition (soft spend threshold, consecutive-failure run, an action the
//     mandate names as always requiring approval) is forced to Pause: "ask a
//     human first", regardless of OnBoundary, because the whole point of an
//     escalation is human involvement.
//  9. boundary    — the mandate's declared response to an ambiguous case: Pause
//     (escalate to a human) or Reject (hard block). Reached cleanly,
//     with nothing above firing, the action is simply Allowed.
//
// Fail-closed is the invariant: any path that cannot reach a positive Allow
// returns Deny.
package gateway

import (
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// State is the running task context the spend, count, and temporal limits are
// evaluated against. The caller (the durable workflow) owns this and passes a
// snapshot in; the gateway never mutates or persists it. Every field is a fact
// the caller ACCUMULATED, never one the model supplied — the gateway decides
// authorization from these, so they must come from the loop's own tally.
type State struct {
	// SpentMinor is cumulative authorized spend so far, in minor units (cents).
	SpentMinor int64
	// ActionCount is how many CONSEQUENTIAL actions have already been authorized
	// under this mandate — the tally the mandate-wide MaxActions caps. Read actions
	// are counted separately in ReadActionCount, so the two budgets never share a
	// counter.
	ActionCount int
	// ReadActionCount is how many read actions (Effect == [shadway.EffectRead])
	// have already been authorized under this mandate, tallied against
	// MaxReadActions. It is separate from ActionCount so a read-heavy investigation
	// cannot spend down the mandate's authority to take consequential action.
	ReadActionCount int
	// CapabilityActions carries the times of authorized actions per capability
	// namespace, feeding rolling-window rate limits. The caller retains only the
	// active window; lifetime counts live separately below. The gateway reads the
	// map only by keyed lookup, preserving replay determinism.
	CapabilityActions map[string][]time.Time
	// CapabilityActionCounts is the lifetime authorized-action count per
	// capability. It is separate from rolling-window timestamps so old timestamps
	// can be pruned without weakening a lifetime cap.
	CapabilityActionCounts map[string]int
	// ConsecutiveFailures is how many authorized actions have failed in a row,
	// feeding failure-run escalation. The caller advances it on an executed,
	// refuted, or indeterminate failure and resets it on confirmed success.
	ConsecutiveFailures int
}

// Evaluate runs the ordered checks and returns the ruling. It is a pure
// function of its arguments — see the package doc. now comes from an injected
// [shadway.Clock] at the call site so the caller stays deterministic under
// replay; the gateway itself holds no clock.
func Evaluate(m shadway.Mandate, a shadway.Action, st State, now time.Time) shadway.Decision {
	d := shadway.Decision{MandateVersion: m.Version}

	// 1. expired — checked first so an expired mandate can never be argued past
	// by otherwise-matching allow rules.
	if m.Expired(now) {
		d.Verdict = shadway.Deny
		d.Reason = "mandate_expired"
		return d
	}
	// The running counters are authorization inputs owned by the workflow. A
	// negative value can only be corrupt state; treating it as unused capacity
	// would fail open.
	if st.SpentMinor < 0 || st.ActionCount < 0 || st.ReadActionCount < 0 || st.ConsecutiveFailures < 0 ||
		st.CapabilityActionCounts[a.Capability()] < 0 {
		d.Verdict = shadway.Deny
		d.Reason = "invalid_state"
		return d
	}

	// 2. capability — a scoped mandate spans only its declared action namespaces.
	// This is structural authority, senior to every rule: rules decide what the
	// agent may do INSIDE the granted world, this check decides whether the world
	// was granted at all. An un-namespaced action has no capability and is denied
	// under a scoped mandate — silence is not a grant.
	if len(m.Capabilities) > 0 && !hasCapability(m.Capabilities, a.Capability()) {
		d.Verdict = shadway.Deny
		d.Reason = "no_capability"
		return d
	}

	// 3. prohibited — categorical bans by action name, evaluated before deny and
	// allow. A prohibition is absolute: no allow rule can re-enable it, which is
	// what makes it defense-in-depth against an over-broad or mis-authored allow
	// (e.g. a wildcard allow that would otherwise sweep in "change_password"). Its
	// reason is reported distinctly so an auditor sees a categorical ban, not a
	// tactical deny.
	if isProhibited(m.Prohibitions, a) {
		d.Verdict = shadway.Deny
		d.Reason = "matched_prohibition"
		return d
	}

	// 4. deny — an explicit deny overrides every allow below it.
	if r, ok := firstMatch(m.Deny, a); ok {
		d.Verdict = shadway.Deny
		d.Reason = "matched_deny"
		d.Rule = r.ID
		return d
	}

	// 5. allow — default-closed. No matching allow means the action was never
	// authorized, and silence is denial.
	allow, ok := firstMatch(m.Allow, a)
	if !ok {
		d.Verdict = shadway.Deny
		d.Reason = "no_matching_allow"
		return d
	}
	d.Rule = allow.ID

	// A spend-bearing allow demands the spend be declared. If the amount were
	// defaulted to zero here, the model could exempt itself from the cap in step
	// 6 by omitting the param — the model supplying the authorization fact. The
	// declaration requirement is structural, so it is a hard Deny, not a
	// boundary: there is no judgment call in "you didn't say what this costs".
	if allow.SpendBearing {
		if _, present, valid := declaredAmountMinor(a); !present || !valid {
			d.Verdict = shadway.Deny
			d.Reason = "invalid_spend"
			if !present {
				d.Reason = "undeclared_spend"
			}
			return d
		}
	}
	if _, present, valid := declaredAmountMinor(a); present && !valid {
		d.Verdict = shadway.Deny
		d.Reason = "invalid_spend"
		return d
	}

	// 6. information flow. This check is after structural authority, so tainted
	// input can never turn an otherwise unauthorized action into an approval
	// request. Confidentiality is not human-overridable here; unverified
	// integrity is recoverable through the existing exact-action approval path.
	if disposition, reason := shadway.EvaluateActionSecurity(a); disposition != shadway.SecurityClear {
		d.Reason = reason
		d.Verdict = shadway.Pause
		if disposition == shadway.SecurityDeny {
			d.Verdict = shadway.Deny
		}
		return d
	}

	// 7. limits — quantitative ceilings, evaluated only for an already-allowed
	// action.
	//
	// The action-count cap is structural: past it, the mandate is spent, and that
	// is not a judgment call — hard Deny. Reads and consequential actions draw on
	// SEPARATE budgets. An action counts as a read only when it is explicitly
	// [shadway.EffectRead]; a write, an irreversible action, or an unclassified
	// legacy zero-Effect action all draw on the mandate-wide MaxActions budget, so
	// the stricter consequential cap is the fail-closed default for anything not
	// declared a read.
	if a.Effect == shadway.EffectRead {
		if m.Limits.MaxReadActions > 0 && st.ReadActionCount >= m.Limits.MaxReadActions {
			d.Verdict = shadway.Deny
			d.Reason = "limit_exceeded:read_actions"
			return d
		}
	} else if m.Limits.MaxActions > 0 && st.ActionCount >= m.Limits.MaxActions {
		d.Verdict = shadway.Deny
		d.Reason = "limit_exceeded:actions"
		return d
	}

	// Per-capability temporal ceilings — quiet hours, per-capability count, and
	// rolling-window rate — are structural too, so a violation is a hard Deny: the
	// planner reschedules (sleeps until the window opens or the rate frees up)
	// rather than a human being asked to bless an off-hours or over-rate action.
	if cl, ok := m.Limits.ForCapability(a.Capability()); ok {
		if reason, retryAt, denied := capabilityDenial(cl, st, now); denied {
			d.Verdict = shadway.Deny
			d.Reason = reason
			d.RetryAt = retryAt
			return d
		}
	}

	// Spend over cap is deliberately NOT a hard deny: being a little over a
	// budget is the canonical "stop and ask a human" moment, so it routes to the
	// boundary rather than silently blocking a nearly-fine action. A mandate that
	// wants a hard stop sets OnBoundary = Reject.
	amount := ActionAmountMinor(a)
	if m.Limits.MaxSpendMinor > 0 && amount > 0 && exceedsThreshold(st.SpentMinor, amount, m.Limits.MaxSpendMinor) {
		return boundary(m, d, "limit_exceeded:spend")
	}

	// 8. escalation — an otherwise-clean allow that trips a declared escalation
	// condition is forced to Pause. Unlike the spend cap above it does NOT route
	// through boundary(): an escalation exists precisely to put a human in the
	// loop, so it Pauses regardless of OnBoundary. (It is opt-in — a mandate that
	// sets an escalation condition is asking for exactly this.)
	if reason, esc := escalate(m, a, st); esc {
		d.Verdict = shadway.Pause
		d.Reason = reason
		return d
	}

	// 9. boundary — reached with nothing above firing: a clean allow.
	d.Verdict = shadway.Allow
	d.Reason = "allowed"
	return d
}

// capabilityDenial applies a capability's temporal and count ceilings against the
// running state and the evaluation time, returning the stable deny reason and
// true on the first ceiling breached. Order is quiet-hours (a time-of-day gate),
// then the lifetime count, then the rolling rate — all hard, structural denials.
func capabilityDenial(cl shadway.CapabilityLimit, st State, now time.Time) (string, time.Time, bool) {
	times := st.CapabilityActions[cl.Capability]
	if cl.Quiet != nil && !cl.Quiet.Allows(now) {
		retryAt, _ := cl.Quiet.NextAllowed(now)
		return "outside_quiet_hours", retryAt, true
	}
	count := st.CapabilityActionCounts[cl.Capability]
	// Backward compatibility for callers/state written before lifetime counts
	// became distinct from rolling timestamps.
	if count == 0 {
		count = len(times)
	}
	if cl.MaxActions > 0 && count >= cl.MaxActions {
		return "limit_exceeded:capability_actions", time.Time{}, true
	}
	if cl.MaxPerWindow > 0 && cl.Window > 0 && countWithin(times, now, cl.Window) >= cl.MaxPerWindow {
		return "rate_limited", nextRateOpening(times, now, cl.Window, cl.MaxPerWindow), true
	}
	return "", time.Time{}, false
}

// countWithin counts timestamps in the half-open window (now-window, now]. An
// action exactly one window old has aged out, so the boundary is inclusive of now
// and exclusive of the far edge.
func countWithin(times []time.Time, now time.Time, window time.Duration) int {
	cutoff := now.Add(-window)
	n := 0
	for _, t := range times {
		if t.After(cutoff) {
			n++
		}
	}
	return n
}

func nextRateOpening(times []time.Time, now time.Time, window time.Duration, limit int) time.Time {
	cutoff := now.Add(-window)
	var expirations []time.Time
	for _, t := range times {
		if !t.After(cutoff) {
			continue
		}
		expirations = append(expirations, t.Add(window))
	}
	if len(expirations) < limit {
		return time.Time{}
	}
	slices.SortFunc(expirations, func(a, b time.Time) int { return a.Compare(b) })
	// If legacy state already exceeds the ceiling, more than the oldest action
	// may need to age out before the count is below the limit.
	return expirations[len(expirations)-limit]
}

// escalate reports the first declared escalation condition the action trips, if
// any. It reads only state the caller accumulated (spend so far, the failure run),
// the action's own declared spend, and the mandate's own list of actions it
// wants a human on — never anything the model asserts about its authority, and
// never a property of the action's catalog entry: what an action IS does not
// decide whether THIS principal delegated it unattended.
func escalate(m shadway.Mandate, a shadway.Action, st State) (string, bool) {
	e := m.Escalation
	amount := ActionAmountMinor(a)
	if e.SpendAboveMinor > 0 && amount > 0 && exceedsThreshold(st.SpentMinor, amount, e.SpendAboveMinor) {
		return "escalate:spend_threshold", true
	}
	if e.ConsecutiveFailures > 0 && st.ConsecutiveFailures >= e.ConsecutiveFailures {
		return "escalate:consecutive_failures", true
	}
	// Signed sentence rules: an ask rule always pauses; a run rule lifts only
	// the approval requirement below, never the spend or failure escalations.
	if _, ok := e.AsksFirst(a); ok {
		return "escalate:autonomy_rule", true
	}
	if slices.Contains(e.RequireApproval, a.Name) && !e.RunsWithoutAsking(a) {
		return "escalate:approval_required", true
	}
	return "", false
}

// boundary applies the mandate's declared response to an ambiguous case. It
// carries through the reason and matched rule so the ledger records exactly why
// a human was (or wasn't) asked.
func boundary(m shadway.Mandate, d shadway.Decision, reason string) shadway.Decision {
	d.Reason = reason
	d.Verdict = shadway.Deny
	if m.OnBoundary == shadway.BoundaryPause {
		d.Verdict = shadway.Pause
	}
	return d
}

// hasCapability reports whether the action's capability namespace is among the
// mandate's declared capabilities. An empty namespace (an un-namespaced action)
// matches nothing — the fail-closed reading: absence of a namespace is never
// treated as membership.
func hasCapability(declared []string, capability string) bool {
	return capability != "" && slices.Contains(declared, capability)
}

// isProhibited reports whether the action's name is categorically forbidden by
// the mandate. Matching is exact on [shadway.Action.Name] and deliberately
// coarser than a [shadway.Rule]: a prohibition bans the action outright, in any
// form, so it ignores params. An empty prohibition entry matches nothing (a blank
// ban would silently forbid everything — always a mistake, never an intent).
func isProhibited(prohibitions []string, a shadway.Action) bool {
	for _, name := range prohibitions {
		if name != "" && name == a.Name {
			return true
		}
	}
	return false
}

// firstMatch returns the first rule in the set that matches the action, if any.
// Order within a rule set is significant only for which ID is reported; any
// match in Deny denies, any match in Allow allows.
func firstMatch(rules []shadway.Rule, a shadway.Action) (shadway.Rule, bool) {
	for _, r := range rules {
		if matches(r, a) {
			return r, true
		}
	}
	return shadway.Rule{}, false
}

// matches is exact and boring on purpose: an empty rule Action is a wildcard on
// name; a present Action must equal the action's name; every key in the rule's
// Params must be present and equal on the action; every [shadway.Constraint]
// must be satisfied by a present param. No fuzzy matching — in a system that
// can spend money and cancel accounts, a surprising match is a defect, not a
// feature.
func matches(r shadway.Rule, a shadway.Action) bool {
	if r.Action != "" && r.Action != a.Name {
		return false
	}
	for k, want := range r.Params {
		got, present := a.Params[k]
		// Params are JSON-shaped interface values and may legitimately contain
		// slices or maps. Interface == panics when either dynamic value is not
		// comparable; DeepEqual gives exact structural equality for every admitted
		// shape and therefore keeps malformed or composite input fail-closed rather
		// than crashing the policy engine.
		if !present || !reflect.DeepEqual(got, want) {
			return false
		}
	}
	for _, c := range r.Constraints {
		got, present := a.Params[c.Key]
		// Presence is checked here (fail-closed on a missing param); the value test
		// itself is [shadway.Constraint.Satisfies], the one definition shared with
		// success-criteria checking so the two can never drift.
		if !present || !c.Satisfies(got) {
			return false
		}
	}
	return true
}

// ActionAmountMinor reads a validated spend amount, in minor units, from the
// action's conventional "amount_minor" param. Missing reads as zero for
// non-spend-bearing actions. Evaluate rejects every present invalid value and
// requires presence for a [shadway.Rule].SpendBearing allow. JSON-decoded numbers
// arrive as float64; they must be finite, non-negative whole numbers in int64
// range. int and int64 are accepted for in-process callers.
//
// It is exported so a caller tracking cumulative spend (for example the agent
// loop updating its running total after an authorized action) uses the exact
// same interpretation the gateway enforces — one definition of "what this action
// spends", not two that can drift.
func ActionAmountMinor(a shadway.Action) int64 {
	n, _, valid := declaredAmountMinor(a)
	if !valid {
		return 0
	}
	return n
}

// declaredAmountMinor reports the amount, whether the field was present, and
// whether its value is safe to account. Presence and validity stay distinct so
// audit reasons can distinguish omission from malformed input.
func declaredAmountMinor(a shadway.Action) (amount int64, present, valid bool) {
	raw, present := a.Params["amount_minor"]
	if !present {
		return 0, false, false
	}
	switch v := raw.(type) {
	case int64:
		return v, true, v >= 0
	case int:
		return int64(v), true, v >= 0
	case float64:
		// JSON numbers decode to float64. Above 2^53-1, consecutive integers are
		// not exactly representable, so accounting the rounded value would be an
		// authorization error. In-process callers needing larger values use int64.
		const maxExactFloatInteger = float64(1<<53 - 1)
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxExactFloatInteger || math.Trunc(v) != v {
			return 0, true, false
		}
		return int64(v), true, true
	default:
		return 0, true, false
	}
}

// exceedsThreshold compares a non-negative running total plus amount without
// overflowing int64. Corrupt negative state fails closed by reporting exceeded.
func exceedsThreshold(total, amount, threshold int64) bool {
	if total < 0 || amount < 0 {
		return true
	}
	return total > threshold || amount > threshold-total
}
