package browserbind

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/judge"
)

// judgeTimeout bounds how long a step waits for a judgment. Past it the step is
// decided without one, which asks: a slow judge costs a question, never an
// unchecked click.
const judgeTimeout = 4 * time.Second

// stepVerdict is the commit barrier's decision for one step: the effect class
// the guard gates it as, whether it waits for a person, and the decision and
// judgment it came from, recorded on the step so a resumed run never has to
// classify it again.
type stepVerdict struct {
	class    EffectClass
	ask      bool
	decision classify.Decision
	judgment *shadway.Judgment
}

// Classify decides a step from its evidence and a recorded judgment through the
// classify decision table, and maps the result onto the barrier's classes. It is
// pure: the judgment is asked for elsewhere (see opRun.classifyStep) and passed
// in, so the same evidence and judgment always give the same verdict.
//
// A payment, agreement, deletion, or message asks by default; the guard still
// lets a mandate that covers the class proceed. A step the table asks about for
// any other reason (no judgment, low confidence, off-task) is gated as
// potentially consequential and asks.
func Classify(ev ActEvidence, objective string, j *shadway.Judgment, p classify.Policy) stepVerdict {
	d := classify.DecideStep(stepEvidence(ev, objective), j, p)
	v := stepVerdict{class: effectClassOf(d.Class), decision: d, judgment: j}
	switch {
	case d.Verdict == classify.VerdictRun && d.Rule == classify.RuleUnresolved:
		// The rules could not name it and it submits nothing: gate it as the
		// barrier always has, without asking.
		v.class = ClassPotentiallyConsequential
	case d.Verdict == classify.VerdictRun:
	default:
		// Block is never configured for browser steps today (mandate
		// prohibitions are the guard's); treat it like ask, never like run.
		v.ask = true
		if !d.Class.Consequential() {
			v.class = ClassPotentiallyConsequential
		}
	}
	return v
}

// classifyStep asks the judge about a step that left the fast path, caching the
// judgment by element fingerprint and URL template for the rest of the drive,
// then decides it. With no judge configured it uses the deterministic rules. The
// judge call is attributed to the run's tenant for admission.
func (d *opRun) classifyStep(ev ActEvidence) stepVerdict {
	se := stepEvidence(ev, d.objective)
	if _, fast := classify.FastPath(se); fast {
		return Classify(ev, d.objective, nil, d.o.policy)
	}
	key := classify.Fingerprint(se)
	if j, ok := d.judgments[key]; ok {
		return Classify(ev, d.objective, &j, d.o.policy)
	}
	j := d.askJudge(se)
	if j.Failure == judge.FailureNotConfigured {
		j = classify.RulesStepJudgment(se)
	}
	if j.Failure == "" {
		if d.judgments == nil {
			d.judgments = make(map[string]shadway.Judgment)
		}
		d.judgments[key] = j
	}
	return Classify(ev, d.objective, &j, d.o.policy)
}

func (d *opRun) askJudge(se classify.StepEvidence) shadway.Judgment {
	if d.o.judge == nil {
		return shadway.Judgment{Source: shadway.JudgmentRules, Failure: judge.FailureNotConfigured}
	}
	ctx, cancel := context.WithTimeout(admission.WithIdentity(d.ctx, d.identity), judgeTimeout)
	defer cancel()
	return judge.Ask(ctx, d.o.judge, classify.StepRequest(se))
}

// stepEvidence converts the barrier's evidence into the classifier's. Typed
// text is dropped here, before anything could send it to a judge: only a
// navigate act's URL and a dialog's message travel as the act's target.
func stepEvidence(ev ActEvidence, objective string) classify.StepEvidence {
	el := ev.Element
	se := classify.StepEvidence{
		Kind: ev.Kind, PageURL: ev.URL, Objective: objective,
		Available: el.Available, Role: el.Role, Name: el.Name, InputType: el.Type, Href: el.Href,
		NearbyText: el.NearbyText, InForm: el.InForm, FormMethod: el.FormMethod, FormAction: el.FormAction,
		SubmitsForm: el.SubmitsForm, FrameOrigin: el.FrameOrigin,
	}
	switch ev.Kind {
	case ActNavigate, classify.ActDialog:
		se.Target = ev.Text
	}
	return se
}

// effectClassOf maps a classifier class onto the barrier's effect classes. The
// barrier's names are what mandates rule on (browser.run/<class>), so they stay
// stable while what decides them changes.
func effectClassOf(c classify.StepClass) EffectClass {
	switch c {
	case classify.StepNavigate, classify.StepDismiss:
		return ClassReadNavigation
	case classify.StepFill:
		return ClassFormPreparation
	case classify.StepSignIn, classify.StepReversibleChange:
		return ClassReversibleWrite
	case classify.StepSend:
		return ClassExternalCommunication
	case classify.StepAgree:
		return ClassCommitment
	case classify.StepDelete:
		return ClassDestructive
	case classify.StepPay:
		return ClassFinancial
	default:
		return ClassPotentiallyConsequential
	}
}

// risk is the classifier risk rank a barrier class covers, for checking that a
// re-found element is not riskier than what was decided for it. The fail-closed
// class covers everything: it was already gated as the worst case.
func (c EffectClass) risk() int {
	switch c {
	case ClassReadNavigation, ClassFormPreparation:
		return classify.StepNavigate.Risk()
	case ClassReversibleWrite:
		return classify.StepReversibleChange.Risk()
	case ClassExternalCommunication:
		return classify.StepSend.Risk()
	case ClassCommitment:
		return classify.StepAgree.Risk()
	case ClassDestructive:
		return classify.StepDelete.Risk()
	default:
		return classify.StepPay.Risk()
	}
}
