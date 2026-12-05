package operation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// BasisRef is a supporting assertion a driver attaches to a proposed effect. In v1
// no driver supplies basis, so any positive MinBasis the consequence demands forces
// a pause. The field exists so a driver can later pass verified facts or evidence
// refs and clear the basis requirement without a guard change.
type BasisRef struct {
	Ref    string
	Status agent.EpistemicStatus
}

// EffectDecision is the deterministic gate's ruling on one proposed effect: whether
// to authorize it, pause for a human decision, or deny it, with the consequence and
// requirements that produced the ruling and the authority version it was judged
// under. Verdict reuses the gateway vocabulary (Allow, Pause, Deny).
type EffectDecision struct {
	Verdict          shadway.Verdict
	Reason           string
	AuthorityVersion string
	Consequence      shadway.Consequence
	Requirements     agent.ExecutionRequirements
	// NeedKind is the need to open when Verdict is Pause: a commitment need for an
	// external commitment, otherwise an approval need.
	NeedKind string
	// DeferUntil, when non-zero, means the effect may not run yet: a workspace
	// rule holds it until a time it allows (a call before 8:00 the recipient's
	// time), or a platform rate or capacity limit is momentarily full. Nothing
	// was claimed and no budget was consumed; the driver waits and re-proposes
	// the same effect. It is set only with an Allow verdict.
	DeferUntil time.Time

	// Rule is the workspace rule that stopped the effect, if one did.
	Rule *rules.Rule
	// Route routes the question an asking rule raises; nil leaves it to the
	// mandate's routing.
	Route *shadway.ApprovalRoute
	// FirstContacts are the people an asking rule was about reaching for the
	// first time; they become known contacts once someone approves.
	FirstContacts []string
	// Explanation tells the job, in plain words, why a rule stopped the
	// effect and what to do instead.
	Explanation string
}

// MandateAuthorizer yields the live signed mandate for a task and the spend already
// authorized under it (the task's own actions plus every operation's committed and
// reserved spend), so the gate checks a new effect's amount against the true
// remaining authority rather than a per-operation view. The app implements it over
// the re-verified mandate and the mandate_usage counters. Its error fails the gate
// closed.
type MandateAuthorizer interface {
	Authorize(ctx context.Context, taskID string) (shadway.Mandate, gateway.State, error)
}

// Guard is the deterministic, fail-closed gate every consequential effect passes
// before dispatch. It turns a proposal into a synthetic action, assesses its
// consequence, evaluates it against the live mandate through the same gateway the
// parent loop uses, folds in the execution requirements, and rules allow, pause, or
// deny. It reads no model output and makes no network call, so identical inputs
// always yield the same ruling. The parent loop still governs the operation as a
// whole; the guard governs each effect the operation takes.
type Guard struct {
	mandates MandateAuthorizer
	rules    RuleChecker
	clock    shadway.Clock
}

// RuleChecker applies the workspace's rules to one change. The guard reads
// them on every effect, so a rule a person adds applies to running jobs.
type RuleChecker interface {
	Check(ctx context.Context, req rulecheck.Request) (rulecheck.Result, error)
	Remember(ctx context.Context, orgID, mode string, addresses []string) error
}

// NewGuard builds the gate over the mandate authorizer and a clock. A nil authorizer
// is a programming error: without it the guard has no authority to judge against and
// every Assess denies.
func NewGuard(mandates MandateAuthorizer, clock shadway.Clock) *Guard {
	if clock == nil {
		clock = systemClock{}
	}
	return &Guard{mandates: mandates, clock: clock}
}

// WithRules has the guard apply the workspace's rules to every effect it
// assesses. Without them only the mandate decides.
func (g *Guard) WithRules(c RuleChecker) *Guard {
	g.rules = c
	return g
}

// Assess rules on one proposed effect. Any port error, or an evaluation that cannot
// complete, denies: the gate never fails open. A pause is returned when the gateway
// escalates, when the requirements demand human approval, or when the consequence
// demands a qualifying basis the proposal cannot supply.
func (g *Guard) Assess(ctx context.Context, op storage.Operation, p EffectProposal) EffectDecision {
	spec := p.Spec
	action := synthesizeAction(op, p, spec)
	cons := shadway.AssessConsequence(action, spec)

	if g.mandates == nil {
		return EffectDecision{Verdict: shadway.Deny, Reason: "no_authority", Consequence: cons}
	}
	mandate, state, err := g.mandates.Authorize(ctx, op.TaskID)
	if err != nil {
		return EffectDecision{Verdict: shadway.Deny, Reason: "authority_unavailable", Consequence: cons}
	}
	if !withinReach(mandate.Reach, p.ActionParams) {
		return EffectDecision{Verdict: shadway.Deny, Reason: ReasonOutsideReach, Consequence: cons}
	}
	// A driver that describes its effect for the rules hands its own
	// ask-first policy to them: the workspace decides what asks.
	askFirst := p.AskFirst && (g.rules == nil || p.Rules == nil)
	dec := gateway.Evaluate(mandate, action, state, g.clock.Now())
	if dec.Verdict == shadway.Deny && dec.Reason == reasonNoMatchingAllow && p.GrantedBy != "" {
		dec = g.grantedByParent(mandate, state, p, askFirst, dec)
	}
	req := agent.Requirements(cons, mandate, dec)

	out := EffectDecision{
		AuthorityVersion: strconv.Itoa(dec.MandateVersion),
		Consequence:      cons, Requirements: req,
	}
	if dec.Verdict != shadway.Deny && g.rules != nil {
		if stopped := g.applyRules(ctx, op, p, spec, &out); stopped {
			return out
		}
	}
	switch {
	case dec.Verdict == shadway.Deny:
		out.Verdict = shadway.Deny
		out.Reason = dec.Reason
	case dec.Verdict == shadway.Pause:
		out.Verdict = shadway.Pause
		out.Reason = dec.Reason
		out.NeedKind = needKindFor(cons)
	case req.HumanApproval:
		out.Verdict = shadway.Pause
		out.Reason = "human_approval_required"
		out.NeedKind = needKindFor(cons)
	case basisShortfall(p.Basis, req):
		out.Verdict = shadway.Pause
		out.Reason = "insufficient_basis"
		out.NeedKind = needKindFor(cons)
	default:
		out.Verdict = shadway.Allow
		out.Reason = dec.Reason
	}
	return out
}

// Rule refusals, as the guard records them.
const (
	reasonRuleUnavailable = "rules_unavailable"
	reasonRulePrefix      = "rule:"
)

// applyRules decides the workspace's rules for an effect. It reports true
// when a rule stopped it, with out filled in: held until an allowed time,
// refused, or paused for the rule's answerer. A rule that cannot be read
// refuses the effect, so the guard never fails open.
func (g *Guard) applyRules(ctx context.Context, op storage.Operation, p EffectProposal, spec shadway.ActionSpec, out *EffectDecision) bool {
	effect := describe(op, p, spec)
	if effect == nil {
		return false
	}
	now := g.clock.Now()
	res, err := g.rules.Check(ctx, rulecheck.Request{
		OrgID: op.OrgID, Mode: op.Mode, TaskID: op.TaskID, Effect: *effect, AmountMinor: p.AmountMinor, At: now,
	})
	if err != nil {
		out.Verdict, out.Reason = shadway.Deny, reasonRuleUnavailable
		out.Explanation = "Shadway could not read the workspace's rules, so it did not make this change. Try again shortly."
		return true
	}
	ruling := res.Ruling
	switch {
	case ruling.Runs():
		if err := g.rules.Remember(ctx, op.OrgID, op.Mode, res.FirstContacts); err != nil {
			out.Verdict, out.Reason = shadway.Deny, reasonRuleUnavailable
			return true
		}
		return false
	case ruling.Waits():
		out.Verdict, out.Reason, out.DeferUntil = shadway.Allow, reasonRulePrefix+ruling.Rule.ID, ruling.Until
	case ruling.Outcome == rules.Never:
		out.Verdict, out.Reason = shadway.Deny, reasonRulePrefix+ruling.Rule.ID
	default:
		out.Verdict, out.Reason = shadway.Pause, reasonRulePrefix+ruling.Rule.ID
		out.NeedKind = needKindFor(out.Consequence)
		out.FirstContacts = res.FirstContacts
		if route, ok := rulecheck.Route(*ruling.Rule, res.OwnerUserID, res.Facts.Job.Due, now); ok {
			out.Route = &route
		}
	}
	out.Rule = ruling.Rule
	out.Explanation = explain(*ruling.Rule, ruling)
	return true
}

// explain tells the job why a rule stopped a change, in the rule's own
// terms: the job reads it as the step's result.
func explain(r rules.Rule, ruling rules.Ruling) string {
	switch {
	case ruling.Waits():
		return "A workspace rule holds this until " + ruling.Until.UTC().Format(time.RFC3339) + ". " + rules.InsteadText(r)
	case r.Outcome == rules.Never:
		return "A workspace rule says Shadway never does this. " + rules.InsteadText(r)
	}
	return "A workspace rule asks someone first. The job keeps working on anything else while it waits."
}

// describe is the effect as the rules read it: the driver's own description,
// or, for an effect whose driver gives none, what its action name and
// audience say. A read is never a rule's concern.
func describe(op storage.Operation, p EffectProposal, spec shadway.ActionSpec) *rules.Effect {
	if p.Rules != nil {
		return p.Rules
	}
	if spec.Effect == shadway.EffectRead {
		return nil
	}
	name := spec.Name
	if name == "" {
		name = op.Kind + "/" + p.Kind
	}
	return rulecheck.BuiltIn(name, p.Audience)
}

// synthesizeAction projects an effect proposal onto the shadway.Action the
// consequence and gateway evaluate. The action name namespaces the effect under its
// operation kind (phone.call/commit, browser.run/submit) so a gateway allow rule can
// target effects distinctly from the placing action. A spend-bearing effect declares
// its amount in params, which is where the gateway reads it.
func synthesizeAction(op storage.Operation, p EffectProposal, spec shadway.ActionSpec) shadway.Action {
	name := spec.Name
	if name == "" {
		name = op.Kind + "/" + p.Kind
	}
	params := make(map[string]any, len(p.ActionParams)+1)
	for k, v := range p.ActionParams {
		params[k] = v
	}
	if p.AmountMinor > 0 {
		params["amount_minor"] = float64(p.AmountMinor)
	}
	return shadway.Action{
		Name: name, Params: params, ParamLabels: p.ParamLabels,
		Effect: spec.Effect, Audience: p.Audience, Execution: spec.Execution, Reason: p.Reason,
	}
}

// ReasonOutsideReach is the denial for a change in an app, or of a kind,
// outside the task's reach.
const ReasonOutsideReach = "outside_reach"

// withinReach checks a change in a connected app against the task's reach.
// Drivers name the app and the kind of change in the effect's params
// ("connector", "effect_type"); an effect that names no app is not an app
// change and is left to the rules. A change that names an app but no kind is
// outside any reach, since the kind cannot be checked.
func withinReach(r *shadway.Reach, params map[string]any) bool {
	if r == nil {
		return true
	}
	app, _ := params["connector"].(string)
	if app == "" {
		return true
	}
	effect, _ := params["effect_type"].(string)
	return effect != "" && r.Allows(app, effect)
}

// reasonNoMatchingAllow is the gateway's denial for an action no allow rule names.
const reasonNoMatchingAllow = "no_matching_allow"

// grantedByParent decides an effect no mandate rule names but whose parent
// action the mandate grants. The grant covers it, bounded by the parent's own
// evaluation (limits, expiry, prohibitions on the parent), and the driver's
// class policy decides whether it proceeds or waits for a person. An effect
// the parent evaluation would not allow stays denied.
func (g *Guard) grantedByParent(mandate shadway.Mandate, state gateway.State, p EffectProposal, askFirst bool, denied shadway.Decision) shadway.Decision {
	parent := gateway.Evaluate(mandate, shadway.Action{Name: p.GrantedBy, Reason: p.Reason}, state, g.clock.Now())
	if parent.Verdict == shadway.Deny {
		return denied
	}
	out := parent
	out.Verdict, out.Reason = shadway.Allow, "granted_by:"+p.GrantedBy
	if askFirst {
		out.Verdict, out.Reason = shadway.Pause, "approval_required"
	}
	return out
}

// needKindFor picks the need a paused effect opens: an external commitment (enroll,
// agree, sign) surfaces as a commitment need, everything else as an approval need.
func needKindFor(c shadway.Consequence) string {
	if c.ExternalCommitment {
		return storage.NeedCommitment
	}
	return storage.NeedApproval
}

// basisShortfall reports whether the proposal falls short of the required number of
// qualifying supporting assertions. In v1 drivers supply no basis, so any positive
// requirement is a shortfall, which is the intended fail-closed behavior until
// drivers pass verified facts.
func basisShortfall(basis []BasisRef, req agent.ExecutionRequirements) bool {
	if req.MinBasis <= 0 {
		return false
	}
	qualifying := 0
	for _, b := range basis {
		if statusConfidence[b.Status] >= statusConfidence[req.MinStatus] {
			qualifying++
		}
	}
	return qualifying < req.MinBasis
}

// statusConfidence ranks epistemic statuses so basis is compared to a MinStatus.
// It mirrors the agent's own ordering; the value is a strength rank, not an id.
var statusConfidence = map[agent.EpistemicStatus]int{
	agent.StatusEstablished:  4,
	agent.StatusCorroborated: 3,
	agent.StatusPlausible:    2,
	agent.StatusUncertain:    1,
}

// needStatusFor maps a paused effect's need kind to the operation status it parks
// at: an input need waits for input, an approval or commitment need waits for a
// decision.
func needStatusFor(kind string) string {
	if kind == storage.NeedInput {
		return storage.OpWaitingInput
	}
	return storage.OpWaitingApproval
}

// effectDigest is the stable identity an approval binds to, so an answer authorizes
// the exact effect it was raised for and cannot apply to a later, different one.
func effectDigest(operationID string, effectIndex int, kind string, amount int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s:%d", operationID, effectIndex, kind, amount)))
	return hex.EncodeToString(sum[:])
}

// effectQuestion is the short prompt a need carries. It prefers the driver's own
// reason and falls back to naming the effect and its consequence level.
func effectQuestion(p EffectProposal, dec EffectDecision) string {
	if p.Reason != "" {
		return p.Reason
	}
	return fmt.Sprintf("approve %s (%s)", p.Kind, dec.Consequence.Level)
}
