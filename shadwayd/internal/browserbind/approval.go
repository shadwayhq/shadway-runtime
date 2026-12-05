package browserbind

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Approvals for consequential browser steps.
//
// A mandate grants browser.run, not each click inside it. The commit barrier
// classifies every step by what it does; a consequential class asks the guard,
// which treats the step as covered by the browser.run grant and applies the
// class policy below: payments, agreements, deletions, messages, and form
// submissions nothing could name wait for a person; reversible writes and
// other clicks proceed.
//
// Waiting keeps everything in place. The run holds its lease and its live
// browser (the page, the form, the login), keeps the session alive, and the
// moment the person approves it performs exactly the step they approved,
// re-verified against the same element. If nobody answers while the session
// can still be held, the run saves its place and lets the browser go; an
// approval later reopens the page and performs the same verified step.

const (
	// maxHold bounds how long a run keeps its browser open for an answer.
	maxHold = 10 * time.Minute
	// holdMargin is session time kept in reserve after a hold, so an approved
	// step still has time to run before the vendor session expires.
	holdMargin = 2 * time.Minute
	// keepAliveEvery keeps the vendor session and the driver connection from
	// idling out while the run waits.
	keepAliveEvery = 30 * time.Second
)

// gate carries what the barrier needs beyond the class to judge a step and,
// if it must wait, to ask a person about it.
type gate struct {
	// submits reports the step submits a form, which turns a step nothing
	// could name into one worth asking about.
	submits bool
	// question is the sentence the person answers.
	question string
	// fields is the structured detail shown with the question.
	fields []byte
	// run and revoke let a hold that runs out park the run cleanly.
	run    storage.BrowserRun
	revoke func()
}

// claimOutcome is what the barrier decided for one step.
type claimOutcome int

const (
	// claimDispatch: the step is claimed and authorized; dispatch it.
	claimDispatch claimOutcome = iota + 1
	// claimEnded: the drive ends here (settled, parked, or deferred).
	claimEnded
	// claimDeclined: a person declined the step; tell the model and go on.
	claimDeclined
)

// classSpec is the action spec a classified consequential act carries into the
// guard. The name namespaces the effect by its class, so a mandate can rule on
// browser acts by consequence; the effect and consequence floor set how hard
// the guard gates it.
func classSpec(class EffectClass, submits bool) shadway.ActionSpec {
	name := "browser.run/" + class.String()
	if class == ClassPotentiallyConsequential && submits {
		name = "browser.run/form_submission"
	}
	spec := shadway.ActionSpec{Name: name, Consequence: class.Consequence()}
	switch class {
	case ClassFinancial, ClassCommitment, ClassDestructive:
		spec.Effect = shadway.EffectIrreversible
	default:
		spec.Effect = shadway.EffectWrite
	}
	return spec
}

// classEffect describes a step for the workspace's rules by its class: a
// payment, an agreement, a deletion, a message. A step the classifier could
// not clear is left undescribed, so the driver's own ask-first policy holds
// rather than a rule that may not cover it.
func classEffect(class EffectClass) *rules.Effect {
	activity, ok := map[EffectClass]rules.Activity{
		ClassReversibleWrite:       rules.Change,
		ClassExternalCommunication: rules.Message,
		ClassCommitment:            rules.Agree,
		ClassFinancial:             rules.Pay,
		ClassDestructive:           rules.Delete,
	}[class]
	if !ok {
		return nil
	}
	// Who a website step reaches is unknown, so rules about reaching people
	// read it as possibly anyone.
	return &rules.Effect{App: "browser", Activities: []rules.Activity{activity}, AudienceUnknown: activity == rules.Message}
}

// claimStep runs the commit barrier and claims the effect a step will
// dispatch. A free class, or a deployment with no guard wired, takes the
// pre-authorized path. A consequential class is judged by the guard; one that
// must wait for a person is held in place until it is answered.
func (d *opRun) claimStep(v stepVerdict, kind string, params []byte, g gate) (storage.OperationEffect, claimOutcome, error) {
	class := v.class
	if !class.RequiresCommit() || !d.h.GuardEnabled() {
		eff, settled, err := d.claimAuthorized(kind, params)
		if err != nil || settled {
			return eff, claimEnded, err
		}
		return eff, claimDispatch, nil
	}

	eff, verdict, err := d.h.ProposeEffect(d.ctx, operation.EffectProposal{
		Kind: kind, Params: params,
		Spec:       classSpec(class, g.submits),
		Reason:     g.question,
		NeedFields: g.fields,
		GrantedBy:  browser.ActionRun,
		// The decision table's verdict: a payment, agreement, deletion, or
		// message, or a step it could not clear, waits for a person unless the
		// mandate has its own rule for the class.
		AskFirst: v.ask,
		Hold:     true,
		Rules:    classEffect(class),
	})
	if err != nil {
		return storage.OperationEffect{}, claimEnded, err
	}
	if !verdict.DeferUntil.IsZero() {
		return storage.OperationEffect{}, claimEnded, d.deferStep(verdict.DeferUntil)
	}
	switch verdict.Verdict {
	case shadway.Allow:
		return eff, claimDispatch, nil
	case shadway.Pause:
		return d.holdForApproval(eff, g)
	default:
		summary := "Stopped: this job's permissions do not cover " + describeClass(class) + " (" + verdict.Reason + ")."
		return storage.OperationEffect{}, claimEnded, d.settle(storage.OpFailed, browser.RunErrActionUnauthorized, summary, g.revoke)
	}
}

// holdForApproval waits in place for a person's answer to a held step. The
// session is kept alive meanwhile; if it cannot be held long enough, the run
// parks and resumes after the answer instead.
func (d *opRun) holdForApproval(eff storage.OperationEffect, g gate) (storage.OperationEffect, claimOutcome, error) {
	wait := d.holdWindow(g.run)
	d.pauseStep(g.run)
	if wait <= 0 {
		return eff, claimEnded, d.parkForApproval(g)
	}
	d.mirrorSession(g.run, d.currentURL, "running")
	decision, err := d.awaitDecision(eff.EffectIndex, wait)
	if err != nil {
		return eff, claimEnded, err
	}
	switch decision {
	case operation.DecisionApproved:
		d.resumeStep(g.run.ID)
		return eff, claimDispatch, nil
	case operation.DecisionDeclined:
		d.resumeStep(g.run.ID)
		return eff, claimDeclined, nil
	case operation.DecisionCanceled:
		return eff, claimEnded, d.settle(storage.OpCanceled, browser.RunErrCanceled, "canceled while waiting for approval", g.revoke)
	default:
		return eff, claimEnded, d.parkForApproval(g)
	}
}

// awaitDecision polls for the answer, keeping the session alive between
// polls. A keepalive that fails means the browser is gone; the wait continues
// and the step resumes from the checkpoint after the answer.
func (d *opRun) awaitDecision(effectIndex int, wait time.Duration) (string, error) {
	deadline := time.Now().Add(wait)
	for {
		slice := min(keepAliveEvery, time.Until(deadline))
		if slice <= 0 {
			slice = time.Second
		}
		decision, err := d.h.AwaitEffectDecision(d.ctx, effectIndex, slice)
		if err != nil || decision != operation.DecisionTimedOut {
			return decision, err
		}
		if !time.Now().Before(deadline) {
			return operation.DecisionTimedOut, nil
		}
		d.keepAlive()
	}
}

// keepAlive sends one cheap command so neither the vendor nor the driver
// treats the waiting session as idle.
func (d *opRun) keepAlive() {
	if d.o.pages == nil || d.lease.SessionID == "" {
		if d.sessionID != "" {
			_, _ = d.o.sessions.Get(context.WithoutCancel(d.ctx), d.sessionID)
		}
		return
	}
	if err := d.o.pages.KeepAlive(d.ctx, d.lease); err != nil {
		d.o.logger.Warn("browserbind: keepalive while waiting for approval", "run", d.runID, "error", err)
	}
}

// holdWindow is how long the run can keep its browser open for an answer:
// the lesser of maxHold and the session's remaining life less a margin.
func (d *opRun) holdWindow(run storage.BrowserRun) time.Duration {
	if d.sessionOpened.IsZero() || run.MaxMinutes <= 0 {
		return maxHold
	}
	left := d.sessionOpened.Add(time.Duration(d.sessionTimeout(run.MaxMinutes))*time.Minute).Sub(d.o.clock.Now().UTC()) - holdMargin
	return min(maxHold, left)
}

// parkForApproval saves the run's place and lets the browser go while the
// approval stays open. Answering it makes the operation leasable again, and
// the resume path reopens the page and performs the approved step.
func (d *opRun) parkForApproval(g gate) error {
	if err := d.o.store.MirrorBrowserRunSession(d.ctx, d.execKey, storage.BrowserRunUpdate{
		Status: browser.RunWaitingInput, CurrentURL: sanitizeURL(d.currentURL),
		ResultSummary: truncate(g.question, 2000),
	}, d.h.Op().EffectsClaimed); err != nil {
		d.o.logger.Warn("browserbind: checkpoint before waiting for approval", "run", d.runID, "error", err)
	}
	d.release(g.revoke)
	d.meterSession()
	return d.h.ReleaseHold(d.ctx)
}

// approvalFields is the structured detail shown with an approval question.
type approvalFields struct {
	Action  string `json:"action"`
	Class   string `json:"class"`
	Host    string `json:"host,omitempty"`
	URL     string `json:"url,omitempty"`
	Role    string `json:"role,omitempty"`
	Element string `json:"element,omitempty"`
}

// pageGate builds the barrier's view of an element-ref step: whether it
// submits a form, and the question a person answers if it must wait.
func pageGate(run storage.BrowserRun, revoke func(), dec decision, el browser.ElementInfo, v stepVerdict, pageURL string) gate {
	class := v.class
	submits := el.Available && (el.SubmitsForm || (el.InForm && (dec.page.act.Submit || pressesEnter(dec.page.act.Keys))))
	host := hostOf(pageURL)
	target := pageTarget(el.Role, el.Name)
	if !el.Available {
		target = "the page"
	}
	verb := map[string]string{
		toolClick: "click", toolType: "submit", toolSelect: "choose", toolPress: "press " + strings.Join(dec.page.act.Keys, "+") + " on",
		toolDialog: "confirm the dialog on",
	}[dec.page.tool]
	if verb == "" {
		verb = dec.page.tool
	}
	question := fmt.Sprintf("Shadway wants to %s %s on %s. %s", verb, target, host, whyAsk(v))
	if dec.page.tool == toolDialog {
		question = fmt.Sprintf("Shadway wants to confirm a dialog on %s. %s", host, whyAsk(v))
	}
	fields, _ := json.Marshal(approvalFields{
		Action: dec.page.tool, Class: class.String(), Host: host, URL: sanitizeURL(pageURL),
		Role: truncate(el.Role, 40), Element: truncate(el.Name, 200),
	})
	return gate{submits: submits, question: question, fields: fields, run: run, revoke: revoke}
}

// pixelGate is the barrier's view of a coordinate step.
func pixelGate(run storage.BrowserRun, revoke func(), ev ActEvidence, v stepVerdict) gate {
	class := v.class
	host := hostOf(ev.URL)
	target := "a control"
	if ev.Element.Available && ev.Element.Name != "" {
		target = pageTarget(ev.Element.Role, ev.Element.Name)
	}
	fields, _ := json.Marshal(approvalFields{
		Action: ev.Kind, Class: class.String(), Host: host, URL: sanitizeURL(ev.URL),
		Role: truncate(ev.Element.Role, 40), Element: truncate(ev.Element.Name, 200),
	})
	return gate{
		submits:  ev.Element.Available && ev.Element.SubmitsForm,
		question: fmt.Sprintf("Shadway wants to click %s on %s. %s", target, host, whyAsk(v)),
		fields:   fields, run: run, revoke: revoke,
	}
}

// whyAsk is the one sentence a person reads about why a step waits: the
// decision table's reason when it gave one, else the class description.
func whyAsk(v stepVerdict) string {
	if v.decision.Reason != "" && v.ask {
		return v.decision.Reason
	}
	return "This looks like " + describeClass(v.class) + "."
}

// describeClass names a consequence class the way a person reads it.
func describeClass(class EffectClass) string {
	switch class {
	case ClassFinancial:
		return "a purchase or payment"
	case ClassCommitment:
		return "accepting or agreeing to something"
	case ClassDestructive:
		return "deleting or cancelling something"
	case ClassExternalCommunication:
		return "sending or posting a message"
	case ClassReversibleWrite:
		return "saving a change"
	default:
		return "submitting a form"
	}
}

// declineNote is what the model is told when a person declines a step.
func declineNote(target string) string {
	return fmt.Sprintf("The person declined your request to act on %s. Do not try it again or work around it. Continue without it if you can; otherwise call fail and say what you needed.", target)
}

// approvedTarget is an approval that outlived the session it was given in and
// could not be replayed as recorded (typed text is never stored). The model
// repeats the step, and the one matching step proceeds without asking again.
type approvedTarget struct {
	class  EffectClass
	digest browser.ElementDigest
}

// preApproved consumes a carried approval when the step matches it exactly:
// the same class on the same element.
func (d *opRun) preApproved(class EffectClass, el browser.ElementInfo) bool {
	if d.approved == nil || !el.Available || d.approved.class != class || d.approved.digest != digestOf(el) {
		return false
	}
	d.approved = nil
	return true
}

// pickUpApproval runs when a parked run resumes. An approved step waiting to
// be dispatched becomes the first thing the run does; a declined one becomes
// a note for the model.
func (d *opRun) pickUpApproval() error {
	effs, err := d.o.store.ListRecentOperationEffects(d.ctx, d.h.Op().ID, 1)
	if err != nil || len(effs) == 0 {
		return err
	}
	eff := effs[0]
	var rec stepRecord
	_ = json.Unmarshal(eff.Params, &rec)
	switch {
	case eff.Status == storage.EffectAuthorized:
		d.pending = &eff
	case eff.Status == storage.EffectDenied && eff.NeedID != "":
		d.note = declineNote(pageTarget(rec.Role, rec.Name))
	}
	return nil
}

// dispatchApproved performs the step a person approved while the run was
// parked. A click is replayed against the same element, re-found on the
// restored page by role, name, and frame origin and re-classified; anything
// that no longer matches is not done, and the model is told why. A step that
// cannot be replayed as recorded is carried to the model's repeat of it.
func (d *opRun) dispatchApproved(run storage.BrowserRun) error {
	eff := *d.pending
	d.pending = nil
	var rec stepRecord
	_ = json.Unmarshal(eff.Params, &rec)
	class, _ := parseClass(rec.Class)
	target := pageTarget(rec.Role, rec.Name)
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return err
	}
	replayable := rec.Kind == toolClick && rec.Role != "" && rec.Origin != ""
	if !replayable {
		d.approved = &approvedTarget{class: class, digest: browser.ElementDigest{Role: rec.Role, Name: rec.Name, FrameOrigin: rec.Origin}}
		d.note = fmt.Sprintf("The person approved your request to act on %s. Do that step again now; it will not ask again.", target)
		return d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "approval carried to the repeated step")
	}
	digest := browser.ElementDigest{Role: rec.Role, Name: rec.Name, FrameOrigin: rec.Origin}
	act := browser.RefAct{Kind: browser.RefClick, ActID: fmt.Sprint(eff.EffectIndex), Ref: rec.Ref, Expect: digest}
	// No live snapshot: the driver re-finds the one element matching the
	// digest and returns it as a candidate without acting.
	res, err := d.o.pages.Perform(d.ctx, d.lease, "", act, run.Sensitive)
	if err == nil && res.Outcome == browser.OutcomeNotApplied && res.Candidate != nil {
		cand := res.Candidate.Element
		// The approval was for the stored class of this exact element. The
		// element is re-found by digest; it is not re-judged, so a resumed run
		// never asks the judge again and a judge that has changed its mind cannot
		// change what the person approved. Only the deterministic floor is
		// re-read: a control that now leads somewhere riskier than the approved
		// class (its link moved to a delete path) is not what was approved.
		candEv := stepEvidence(ActEvidence{Kind: ActClick, Element: cand, URL: d.currentURL}, "")
		if digestOf(cand) == digest && classify.Floor(candEv).Risk() <= class.risk() {
			act.Ref, act.Expect = cand.Ref, digestOf(cand)
			res, err = d.o.pages.Perform(d.ctx, d.lease, res.Candidate.SnapshotID, act, run.Sensitive)
		}
	}
	if err == nil && res.Outcome == browser.OutcomeNotApplied {
		d.note = fmt.Sprintf("The person approved %s, but the page changed and that element is no longer there, so it was not done. Look at the page and decide again.", target)
	}
	_, err = d.settlePageStep(run, eff.EffectIndex, res, err)
	return err
}
