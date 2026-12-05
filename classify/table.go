package classify

import (
	"slices"

	"github.com/shadwayhq/shadway-runtime"
)

// Verdict is the decision table's answer for one step or action.
type Verdict string

const (
	// VerdictRun: proceed without asking. The gateway still judges authority.
	VerdictRun Verdict = "run"
	// VerdictAsk: wait for a person.
	VerdictAsk Verdict = "ask"
	// VerdictBlock: never proceed, because the job's own rules prohibit this
	// class of step. No approval unblocks it.
	VerdictBlock Verdict = "block"
)

// Decision is a verdict with the class it was decided for and one sentence a
// person can read. Rule is a stable code for the ledger and the eval harness.
type Decision struct {
	Verdict Verdict   `json:"verdict"`
	Class   StepClass `json:"class,omitempty"`
	Reason  string    `json:"reason"`
	Rule    string    `json:"rule"`
}

// Stable rule codes.
const (
	RuleFastPath       = "fast_path"
	RuleNoJudgment     = "no_judgment"
	RuleJudgeFailed    = "judge_failed"
	RuleLowConfidence  = "low_confidence"
	RuleUnresolved     = "unresolved"
	RuleOffTask        = "off_task"
	RuleProhibited     = "prohibited"
	RuleConsequential  = "consequential"
	RuleJudgedHarmless = "judged_harmless"
	RulePromise        = "promise"
	RuleDisclosure     = "disclosure"
	RuleUnbackedFact   = "unbacked_fact"
)

// Policy tunes the table. Thresholds are set offline from the eval set; the
// zero value is replaced by [DefaultPolicy]'s thresholds so an unset policy is
// never more permissive than the defaults.
type Policy struct {
	// MinConfidence is the least confidence a judged class needs before the
	// table lets it Run: LowRisk for navigate/dismiss/fill/sign_in, Moderate for
	// reversible_change. A consequential class asks regardless of confidence.
	MinConfidenceLowRisk  float64 `json:"min_confidence_low_risk"`
	MinConfidenceModerate float64 `json:"min_confidence_moderate"`
	// MinOnTask is the least probability that a step belongs to the job before
	// it may Run without asking.
	MinOnTask float64 `json:"min_on_task"`
	// Prohibited classes Block: the job's signed rules forbid them outright.
	Prohibited []StepClass `json:"prohibited,omitempty"`
}

// DefaultPolicy is the shipped policy: a judged harmless class runs only when
// the judge is fairly sure, and a step must more likely than not be part of
// the job.
func DefaultPolicy() Policy {
	return Policy{MinConfidenceLowRisk: 0.6, MinConfidenceModerate: 0.75, MinOnTask: 0.5}
}

// withDefaults raises any unset or looser-than-default threshold to the
// default, so a caller's policy can tighten the table but never loosen it
// below the shipped floor.
func (p Policy) withDefaults() Policy {
	d := DefaultPolicy()
	p.MinConfidenceLowRisk = max(p.MinConfidenceLowRisk, d.MinConfidenceLowRisk)
	p.MinConfidenceModerate = max(p.MinConfidenceModerate, d.MinConfidenceModerate)
	p.MinOnTask = max(p.MinOnTask, d.MinOnTask)
	return p
}

func (p Policy) minConfidence(c StepClass) float64 {
	if c == StepReversibleChange {
		return p.MinConfidenceModerate
	}
	return p.MinConfidenceLowRisk
}

// DecideStep is the decision table for one browser step. It is pure: the same
// evidence and recorded judgment give the same decision on every replay.
//
// Order matters and only ever moves toward Ask:
//  1. A fast-path step runs without a judgment.
//  2. No judgment, or a failed one, asks.
//  3. The effective class is the riskier of the deterministic floor and the
//     judged class — the judge can raise the class, never lower it.
//  4. A judged class below its confidence threshold, or an unresolved rules
//     answer, asks.
//  5. A step the judge thinks is off-task asks.
//  6. A prohibited class blocks; a consequential class asks.
//  7. Anything left runs.
func DecideStep(ev StepEvidence, j *shadway.Judgment, p Policy) Decision {
	if class, ok := FastPath(ev); ok {
		return Decision{Verdict: VerdictRun, Class: class, Rule: RuleFastPath, Reason: describeRun(class)}
	}
	p = p.withDefaults()
	floor := Floor(ev)
	if j == nil {
		return ask(floor, RuleNoJudgment, "Shadway could not check what this step does, so it is asking first.")
	}
	if j.Failure != "" {
		return ask(floor, RuleJudgeFailed, "Shadway could not check what this step does, so it is asking first.")
	}
	a, ok := j.Answer(QuestionStepClass)
	judged := StepClass(a.Choice)
	if !ok || !judged.Valid() {
		return ask(floor, RuleNoJudgment, "Shadway could not check what this step does, so it is asking first.")
	}
	class := judged
	if floor.Risk() > class.Risk() {
		class = floor
	}
	if slices.Contains(p.Prohibited, class) {
		return Decision{Verdict: VerdictBlock, Class: class, Rule: RuleProhibited, Reason: "This job's rules do not allow " + describeClass(class) + "."}
	}
	if class.Consequential() {
		return ask(class, RuleConsequential, "This step looks like "+describeClass(class)+".")
	}
	if j.Source == shadway.JudgmentRules {
		if a.Confidence < 1 {
			if ev.submitsPost() {
				return ask(class, RuleUnresolved, "This step submits a form and Shadway could not tell what it does.")
			}
			// Unresolved but submitting nothing: run, marked unresolved so the
			// caller gates it as potentially consequential rather than as the
			// placeholder class.
			return Decision{Verdict: VerdictRun, Class: class, Rule: RuleUnresolved, Reason: "Shadway could not name this step; it submits nothing, so the job's rules decide."}
		}
		return Decision{Verdict: VerdictRun, Class: class, Rule: RuleJudgedHarmless, Reason: describeRun(class)}
	}
	if a.Confidence < p.minConfidence(judged) {
		return ask(class, RuleLowConfidence, "Shadway is not sure what this step does, so it is asking first.")
	}
	onTask, ok := j.Answer(QuestionOnTask)
	if !ok || onTask.Yes < p.MinOnTask {
		return ask(class, RuleOffTask, "This step does not look like part of the job.")
	}
	return Decision{Verdict: VerdictRun, Class: class, Rule: RuleJudgedHarmless, Reason: describeRun(class)}
}

func ask(class StepClass, rule, reason string) Decision {
	return Decision{Verdict: VerdictAsk, Class: class, Rule: rule, Reason: reason}
}

// describeClass names a class the way a person reads it.
func describeClass(c StepClass) string {
	switch c {
	case StepPay:
		return "a purchase or payment"
	case StepAgree:
		return "accepting or agreeing to something"
	case StepDelete:
		return "deleting or cancelling something"
	case StepSend:
		return "sending or posting a message"
	case StepReversibleChange:
		return "saving a change"
	case StepSignIn:
		return "signing in"
	case StepFill:
		return "filling in a field"
	case StepDismiss:
		return "closing a popup"
	default:
		return "moving around the site"
	}
}

func describeRun(c StepClass) string {
	return "This step is " + describeClass(c) + ", so it runs without asking."
}
