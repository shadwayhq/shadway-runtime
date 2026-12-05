package browserbind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// The element-ref loop: observe an accessibility tree, reason, describe the
// target, classify it, claim, act by ref, settle. It shares the operation
// runtime, the commit barrier, and the progress governor with the pixel loop;
// only how the page is seen and touched differs.
//
// The load-bearing property is that the element the barrier classified is
// the element that is acted on. The runtime describes the ref, checks the
// model's copy of its role and name, classifies that description, and sends
// its digest with the act; the driver re-derives the digest immediately
// before acting and refuses on any difference.

// maxRefusals is how many consecutive turns may be refused before any claim
// (a target that did not match its ref) before the run stops. Refused turns
// consume no step budget, so this is what bounds them.
const maxRefusals = 3

// maxTurnFailureReason bounds a recorded failure reason; a vendor error can
// carry a long body.
const maxTurnFailureReason = 1000

// startPages attaches the page driver to the new session and opens the run's
// start page. The start page is runtime-owned navigation, not a model step,
// so it claims no effect.
func (d *opRun) startPages(run storage.BrowserRun, revoke func()) error {
	if err := d.attachAndGo(run.StartURL); err != nil {
		d.o.logger.Error("browserbind: attach page driver", "run", d.runID, "session", d.sessionID, "error", err)
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be started. This is a Shadway problem, not the website.", revoke)
	}
	url := run.StartURL
	if d.obs != nil {
		url = d.obs.URL
	}
	d.mirrorSession(run, url, "running")
	return d.loopPages(run, revoke)
}

// resumePages reattaches after a takeover, reconciles the last unresolved
// effect from a fresh observation, and drives on.
func (d *opRun) resumePages(run storage.BrowserRun) error {
	if err := d.attachAndGo(""); err != nil {
		d.o.logger.Error("browserbind: reattach page driver", "run", d.runID, "session", d.sessionID, "error", err)
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be reconnected. This is a Shadway problem, not the website.", nil)
	}
	obs, err := d.observePage(run)
	if err != nil {
		d.o.logger.Error("browserbind: observe page after takeover", "run", d.runID, "session", d.sessionID, "error", err)
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser stopped responding. This is a Shadway problem, not the website.", nil)
	}
	if err := d.reconcileLastPage(obs); err != nil {
		return err
	}
	if err := d.pickUpApproval(); err != nil {
		return err
	}
	d.resumeStep(run.ID)
	d.obs = &obs
	return d.loopPages(run, nil)
}

// attachAndGo attaches under this drive's lease and, when url is set, opens
// it. A start page that fails to load is logged, not fatal: the model sees
// the blank page and the objective, and can navigate itself.
func (d *opRun) attachAndGo(url string) error {
	d.lease.SessionID = d.sessionID
	if err := d.o.pages.Attach(d.ctx, d.lease); err != nil {
		return err
	}
	if url == "" {
		return nil
	}
	res, err := d.o.pages.Perform(d.ctx, d.lease, "", browser.RefAct{Kind: browser.RefNavigate, URL: url}, false)
	if err != nil || res.Outcome != browser.OutcomeApplied {
		d.o.logger.Warn("browserbind: start page did not load", "run", d.runID, "error", err, "code", res.Code)
		return nil
	}
	d.obs = res.Observation
	return nil
}

// detach disconnects the page driver so a stale connection never answers the
// next lease holder's dialogs. Best effort: the sidecar also drops idle
// connections.
func (d *opRun) detach() {
	if d.o.pages == nil || d.lease.SessionID == "" {
		return
	}
	if err := d.o.pages.Detach(context.WithoutCancel(d.ctx), d.lease); err != nil {
		d.o.logger.Warn("browserbind: detach page driver", "run", d.runID, "error", err)
	}
	d.lease.SessionID = ""
}

// loopPages is the element-ref observe, reason, claim, act, settle cycle.
func (d *opRun) loopPages(run storage.BrowserRun, revoke func()) error {
	for {
		auth, stop, err := d.preStep(run, revoke)
		if stop {
			return err
		}
		steps := d.h.Op().EffectsClaimed
		if d.sensitive {
			run.Sensitive = true
		}

		obs, err := d.observePage(run)
		if err != nil {
			if browser.IsLeaseLost(err) {
				// Another drive holds the session now; it owns the run.
				return err
			}
			d.o.logger.Error("browserbind: observe page", "run", d.runID, "session", d.sessionID, "error", err)
			return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser stopped responding. This is a Shadway problem, not the website.", revoke)
		}
		d.currentURL = obs.URL
		if obs.Title != "" {
			d.title = obs.Title
		}
		if !hostAllowed(obs.URL, d.allowedFor) {
			return d.settle(storage.OpFailed, browser.RunErrDomainBlocked, "The browser reached a site outside the domains this job may visit, so it stopped.", revoke)
		}

		if d.pending != nil {
			d.currentURL = obs.URL
			if err := d.dispatchApproved(run); err != nil {
				return err
			}
			continue
		}

		d.seen = pageStateOf(obs)
		withheld := false
		if run.Sensitive {
			obs, withheld = d.guardSensitive(obs)
		}
		history, err := d.history(d.seen)
		if err != nil {
			d.release(revoke)
			return err
		}
		progress := govern(history, obs.URL)
		if progress.stop {
			return d.settle(storage.OpFailed, progress.code, progress.reason, revoke)
		}

		notes, unread := d.personNotes()
		dec, err := d.o.reason.DecidePage(d.ctx, pageDecideInput{
			run: d.reasonerView(run, steps), authority: toTaskAuthority(auth), obs: obs,
			history: history, warning: joinNotes(progress.warning, d.note), pageText: d.pageText, vision: d.vision,
			withheld: withheld, notes: notes,
		})
		d.note, d.pageText = "", ""
		if err != nil {
			d.modelFailed(run, err)
			return d.settle(storage.OpFailed, browser.RunErrModelError, "The browsing model did not respond. This is a Shadway problem, not the website.", revoke)
		}
		if err := d.o.store.MarkBrowserRunNotesDelivered(d.ctx, d.runID, unread); err != nil {
			d.o.logger.Warn("browserbind: mark notes read", "run", d.runID, "error", err)
		}

		settled, err := d.applyPageDecision(run, auth, dec, obs, revoke)
		if err != nil || settled {
			return err
		}
		if n := dec.page.skipped; n > 0 {
			d.note = joinNotes(d.note, fmt.Sprintf("Your last answer had %d more tool calls after the first; only the first ran. Send one per answer.", n))
		}
	}
}

// observePage returns the observation the last act brought back, or takes a
// fresh one. A driver that lost its connection (a sidecar restart, an idle
// drop) is reattached once.
func (d *opRun) observePage(run storage.BrowserRun) (browser.Observation, error) {
	if d.obs != nil && !d.look {
		o := *d.obs
		d.obs = nil
		return o, nil
	}
	d.obs = nil
	spec := browser.ObserveSpec{Sensitive: run.Sensitive, Screenshot: d.look && d.vision && !run.Sensitive}
	d.look = false
	obs, err := d.o.pages.Observe(d.ctx, d.lease, spec)
	if browser.IsDetached(err) {
		if err := d.o.pages.Attach(d.ctx, d.lease); err != nil {
			return browser.Observation{}, err
		}
		obs, err = d.o.pages.Observe(d.ctx, d.lease, spec)
	}
	return obs, err
}

// applyPageDecision turns one element-ref decision into a settle, a park, a
// refusal, or one claimed effect.
func (d *opRun) applyPageDecision(run storage.BrowserRun, auth operation.Authority, dec decision, obs browser.Observation, revoke func()) (bool, error) {
	if dec.kind == decisionPage || dec.kind == decisionProtectedFill {
		d.noteStep(dec.page, obs)
	}
	switch dec.kind {
	case decisionDone:
		return true, d.settle(storage.OpCompleted, "", dec.summary, revoke)
	case decisionFail:
		return true, d.settle(storage.OpFailed, browser.RunErrAgentFailed, dec.summary, revoke)
	case decisionRequestInput:
		return true, d.awaitInput(run, dec.summary, revoke)
	case decisionProtocol:
		return d.slip(run, dec, revoke)
	case decisionPage:
		return d.executePageDecision(run, dec, obs, revoke)
	case decisionProtectedFill:
		return d.executePageProtectedFill(run, toTaskAuthority(auth), dec, obs, revoke)
	default:
		return true, d.settle(storage.OpFailed, browser.RunErrModelProtocol, "The browsing model gave an answer Shadway could not act on.", revoke)
	}
}

// executePageDecision describes and checks a targeted act's element before
// anything is claimed, then classifies and executes it.
func (d *opRun) executePageDecision(run storage.BrowserRun, dec decision, obs browser.Observation, revoke func()) (bool, error) {
	p := dec.page
	if p.tool == toolReadText || p.tool == toolLook {
		return d.executeRead(run, dec, obs)
	}
	if p.tool == toolCapture {
		return d.executeCapture(run, dec, obs, revoke)
	}

	var el browser.ElementInfo
	if p.act.Ref != "" {
		got, ok, settled, err := d.resolveTarget(obs, p, revoke)
		if !ok {
			return settled, err
		}
		el = got
	}
	d.refusals = 0

	v, linked := d.classifyPage(dec, el, obs)
	return d.executePageStep(run, dec, obs, el, v, linked, revoke)
}

// refuse ends a turn before any claim and tells the model why next turn.
// Refusals consume no step budget, so maxRefusals bounds them.
func (d *opRun) refuse(revoke func(), note string) (bool, error) {
	d.refusals++
	if d.refusals >= maxRefusals {
		return true, d.settle(storage.OpFailed, browser.RunErrModelProtocol,
			"stopped after the browsing model's last answers could not be acted on: "+note, revoke)
	}
	d.note = note
	return false, nil
}

// slip handles an answer that broke the tool protocol: no tool call, several,
// or one missing what it needs. Model output varies from sample to sample, so
// one bad answer is a turn to take again, not a run to end; the turn is
// refused, which spends no step budget, and maxRefusals in a row still stop
// the run. The reason is logged by shape only, for the next diagnosis.
func (d *opRun) slip(run storage.BrowserRun, dec decision, revoke func()) (bool, error) {
	t := dec.turn
	d.o.logger.Warn("browserbind: model answer could not be acted on", "run", d.runID, "model", run.Model,
		"reason", dec.summary, "stop", t.stop, "calls", t.calls, "provider", t.provider)
	if err := d.o.store.RecordBrowserTurnFailure(d.ctx, storage.BrowserTurnFailure{
		RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, Reason: dec.summary, StopReason: string(t.stop),
		ToolCalls: t.calls, OutputTokens: t.output, ReasoningTokens: t.reasoning, Model: t.model, Provider: t.provider,
	}); err != nil {
		d.o.logger.Warn("browserbind: record failed turn", "run", d.runID, "error", err)
	}
	note := "Your last answer could not be used (" + dec.summary + "). Call exactly one tool, with all of its required arguments."
	if t.stop == modeldriver.StopMaxTokens && t.calls == 0 {
		// Out of room is not a protocol mistake: the model was still thinking
		// when its budget ran out. Say so, and point at what keeps answers short.
		note = "Your last answer ran out of room before you chose an action. Think briefly, then act. To report text from the page, capture it instead of retyping it."
	}
	return d.refuse(revoke, note)
}

// modelFailed records a browsing-model call that returned an error instead of
// an answer. The run settles as model_error either way; this keeps the
// vendor's reason, which the run's own summary is too plain to carry.
func (d *opRun) modelFailed(run storage.BrowserRun, err error) {
	d.o.logger.Error("browserbind: browsing model call failed", "run", d.runID, "model", run.Model,
		"class", modeldriver.ClassOf(err), "error", err)
	if rerr := d.o.store.RecordBrowserTurnFailure(d.ctx, storage.BrowserTurnFailure{
		RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, Reason: truncate("model call failed: "+err.Error(), maxTurnFailureReason),
		Model: run.Model,
	}); rerr != nil {
		d.o.logger.Warn("browserbind: record failed turn", "run", d.runID, "error", rerr)
	}
}

// classifyPage decides an element-ref act's effect class from the element the
// ref resolved to. linked reports that the act is a dialog accept covered by
// the approval the act that opened the dialog already holds.
func (d *opRun) classifyPage(dec decision, el browser.ElementInfo, obs browser.Observation) (stepVerdict, bool) {
	p := dec.page
	ev := ActEvidence{Kind: pageEvidenceKind(p.tool), Text: p.act.Text, Element: el, URL: obs.URL, Subgoal: dec.summary}
	switch p.tool {
	case toolType:
		if p.act.Submit && el.InForm {
			// Enter in a field submits its form implicitly: classify it as the
			// submission it is, not as typing.
			ev.Kind = ActKey
			ev.Element.SubmitsForm = true
		}
	case toolPress:
		if pressesEnter(p.act.Keys) {
			if !el.Available {
				// Enter on whatever has focus could submit anything; without a
				// ref there is no element to judge it by.
				return stepVerdict{class: ClassPotentiallyConsequential, ask: true, decision: classify.Decision{
					Verdict: classify.VerdictAsk, Rule: classify.RuleNoJudgment,
					Reason: "Pressing Enter here could submit anything, so Shadway is asking first.",
				}}, false
			}
			if el.InForm {
				ev.Element.SubmitsForm = true
			}
		}
	case toolDialog:
		return d.classifyDialog(dec, obs)
	case toolNavigate:
		ev.Text = p.act.URL
	}
	return d.classifyStep(ev), false
}

// classifyDialog classifies answering a held dialog. Dismissing, or accepting
// an alert or a leave-page prompt, changes nothing on the principal's behalf.
// Accepting a confirm or prompt is judged by its message, unless the act that
// opened it already cleared the barrier as a consequential class: then the
// accept is part of that approved act, and the user is not asked twice.
func (d *opRun) classifyDialog(dec decision, obs browser.Observation) (stepVerdict, bool) {
	dlg := obs.Dialog
	if dlg == nil || !dec.page.act.Accept || dlg.Type == "alert" || dlg.Type == "beforeunload" {
		return stepVerdict{class: ClassReadNavigation, decision: classify.Decision{Verdict: classify.VerdictRun, Class: classify.StepDismiss, Rule: classify.RuleFastPath}}, false
	}
	if class, ok := d.approvedTrigger(dlg); ok {
		return stepVerdict{class: class, decision: classify.Decision{Verdict: classify.VerdictRun, Rule: "approved_trigger"}}, true
	}
	return d.classifyStep(ActEvidence{Kind: classify.ActDialog, Text: dlg.Message, URL: obs.URL, Subgoal: dec.summary}), false
}

// approvedTrigger reports whether the act that opened dlg was a consequential
// act that passed the barrier and reached the page, and returns its class.
func (d *opRun) approvedTrigger(dlg *browser.Dialog) (EffectClass, bool) {
	idx, err := strconv.Atoi(dlg.ActID)
	if err != nil {
		return 0, false
	}
	effects, err := d.o.store.ListRecentOperationEffects(d.ctx, d.h.Op().ID, historySteps+stopAfterUnchanged)
	if err != nil {
		return 0, false
	}
	for _, eff := range effects {
		if eff.EffectIndex != idx {
			continue
		}
		var rec stepRecord
		if json.Unmarshal(eff.Params, &rec) != nil {
			return 0, false
		}
		class, ok := parseClass(rec.Class)
		if !ok || !class.RequiresCommit() || eff.Status == storage.EffectDenied || eff.Resolution == storage.ResolutionNotApplied {
			return 0, false
		}
		return class, true
	}
	return 0, false
}

// executePageStep claims the effect through the barrier and dispatches it.
func (d *opRun) executePageStep(run storage.BrowserRun, dec decision, obs browser.Observation, el browser.ElementInfo, v stepVerdict, linked bool, revoke func()) (bool, error) {
	class := v.class
	params, _ := json.Marshal(newPageStepRecord(dec, obs.URL, d.seen, el, class).withVerdict(v))
	var (
		eff     storage.OperationEffect
		outcome = claimDispatch
		err     error
	)
	if linked || d.preApproved(class, el) {
		var settled bool
		eff, settled, err = d.claimAuthorized(dec.page.tool, params)
		if settled {
			outcome = claimEnded
		}
	} else {
		eff, outcome, err = d.claimStep(v, dec.page.tool, params, pageGate(run, revoke, dec, el, v, obs.URL))
	}
	switch {
	case err != nil || outcome == claimEnded:
		return true, err
	case outcome == claimDeclined:
		d.note = declineNote(pageTarget(el.Role, el.Name))
		return false, nil
	}
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return false, err
	}

	act := dec.page.act
	act.ActID = strconv.Itoa(eff.EffectIndex)
	if el.Available {
		act.Expect = digestOf(el)
	}
	res, err := d.o.pages.Perform(d.ctx, d.lease, obs.SnapshotID, act, run.Sensitive)
	if err == nil && res.Outcome == browser.OutcomeNotApplied && res.Candidate != nil && act.Ref != "" {
		res, err = d.rematch(dec, obs, el, act, res)
	}
	return d.settlePageStep(run, eff.EffectIndex, res, err)
}

// rematch resends an act to the one element a harmless re-render put in its
// target's place, under the same claimed effect. That is safe only because
// the first attempt was refused before dispatch, and only when the candidate
// classifies the same and describes the same control; anything else settles
// not_applied and the model decides again.
func (d *opRun) rematch(dec decision, obs browser.Observation, el browser.ElementInfo, act browser.RefAct, res browser.ActResult) (browser.ActResult, error) {
	cand := res.Candidate.Element
	// The candidate must describe the same control and must not sit on a riskier
	// deterministic floor than the original: the class was decided (and perhaps
	// approved) for the original, so a re-render may inherit it but never widen it.
	ev := ActEvidence{Kind: pageEvidenceKind(dec.page.tool), Element: cand, URL: obs.URL}
	orig := ActEvidence{Kind: ev.Kind, Element: el, URL: obs.URL}
	if !sameControl(el, cand) || classify.Floor(stepEvidence(ev, "")).Risk() > classify.Floor(stepEvidence(orig, "")).Risk() {
		return res, nil
	}
	act.Ref, act.Expect = cand.Ref, digestOf(cand)
	return d.o.pages.Perform(d.ctx, d.lease, res.Candidate.SnapshotID, act, false)
}

// settlePageStep resolves a dispatched effect from the driver's answer and
// keeps the observation it brought back for the next turn.
func (d *opRun) settlePageStep(run storage.BrowserRun, effectIndex int, res browser.ActResult, err error) (bool, error) {
	switch {
	case browser.IsLeaseLost(err):
		// The driver refused before acting: another drive holds the session.
		if settleErr := d.settleStep(effectIndex, storage.ResolutionNotApplied, "page driver lease moved"); settleErr != nil {
			return true, settleErr
		}
		return true, err
	case err != nil && browser.IsActIndeterminate(err):
		return false, d.h.SettleEffect(d.ctx, storage.EffectSettle{
			EffectIndex: effectIndex, Status: storage.EffectIndeterminate, Error: "act outcome unknown",
		})
	case err != nil:
		return false, d.settleStep(effectIndex, storage.ResolutionNotApplied, truncate(err.Error(), 240))
	}
	d.obs = res.Observation
	switch res.Outcome {
	case browser.OutcomeApplied:
		if err := d.settleStep(effectIndex, storage.ResolutionApplied, ""); err != nil {
			return false, err
		}
		url, hash := d.currentURL, ""
		if res.Observation != nil {
			url, hash = res.Observation.URL, res.Observation.TreeHash
			if res.Observation.Title != "" {
				d.title = res.Observation.Title
			}
		}
		d.recordStep(run, url)
		d.mirrorSession(run, url, "running")
		d.keepFrame(run, hash)
		return false, nil
	case browser.OutcomeNotApplied:
		return false, d.settleStep(effectIndex, storage.ResolutionNotApplied, truncate(refusalText(res), 240))
	default:
		return false, d.h.SettleEffect(d.ctx, storage.EffectSettle{
			EffectIndex: effectIndex, Status: storage.EffectIndeterminate, Error: truncate("act outcome unknown: "+res.Message, 240),
		})
	}
}

// executeRead runs read_text or look. Both only read the page, but each is a
// model step, so each claims an effect and spends budget.
func (d *opRun) executeRead(run storage.BrowserRun, dec decision, obs browser.Observation) (bool, error) {
	params, _ := json.Marshal(newPageStepRecord(dec, obs.URL, d.seen, browser.ElementInfo{}, ClassReadNavigation))
	eff, settled, err := d.claimAuthorized(dec.page.tool, params)
	if err != nil || settled {
		return settled, err
	}
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return false, err
	}
	switch dec.page.tool {
	case toolLook:
		if !d.vision || run.Sensitive {
			return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "screenshots are unavailable on this run")
		}
		d.look = true
	default:
		text, err := d.o.pages.ReadText(d.ctx, d.lease, obs.SnapshotID, dec.page.act.Ref)
		if err != nil {
			// The next turn observes afresh rather than reusing this snapshot,
			// so a dropped browser connection is reattached or ends the run.
			d.o.logger.Warn("browserbind: read page text", "run", d.runID, "session", d.sessionID, "error", err)
			return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "could not read the page text")
		}
		d.pageText = text
		// Reading changes nothing, so the observation still stands.
		d.obs = &obs
	}
	d.refusals = 0
	d.recordStep(run, obs.URL)
	return false, d.settleStep(eff.EffectIndex, storage.ResolutionApplied, "")
}

// reconcileLastPage settles the newest unresolved effect after a takeover. An
// address or a tree that moved since the step is evidence it landed;
// otherwise the outcome is unknown. It never re-dispatches.
func (d *opRun) reconcileLastPage(obs browser.Observation) error {
	effs, err := d.o.store.ListUnresolvedOperationEffects(d.ctx, d.h.Op().ID)
	if err != nil || len(effs) == 0 {
		return err
	}
	eff := effs[0] // newest first
	if eff.Status == storage.EffectAuthorized {
		// An approved step not yet dispatched: pickUpApproval handles it.
		return nil
	}
	var rec stepRecord
	_ = json.Unmarshal(eff.Params, &rec)
	verdict := d.o.reason.Reconcile(d.ctx, reconcileInput{
		operationID: d.h.Op().ID,
		step:        storage.BrowserRunStep{URLBefore: rec.URLBefore},
		currentURL:  obs.URL,
		treeBefore:  rec.Tree,
		treeNow:     pageStateOf(obs).tree,
	})
	resolution := storage.ResolutionUnknown
	if verdict == storage.BrowserStepApplied {
		resolution = storage.ResolutionApplied
	}
	if eff.Status == storage.EffectDispatching {
		if err := d.h.SettleEffect(d.ctx, storage.EffectSettle{EffectIndex: eff.EffectIndex, Status: storage.EffectIndeterminate}); err != nil {
			return err
		}
	}
	return d.h.SettleEffect(d.ctx, storage.EffectSettle{
		EffectIndex: eff.EffectIndex, Status: storage.EffectResolved, Resolution: resolution,
		Error: "reconciled by observation after takeover",
	})
}

// newPageStepRecord captures an element-ref step before dispatch. Typed text
// is reduced to its length; the element's role and name are the same web
// content the model was shown.
func newPageStepRecord(dec decision, currentURL string, before pageState, el browser.ElementInfo, class EffectClass) stepRecord {
	p := dec.page
	rec := stepRecord{
		Kind:      p.tool,
		Reason:    truncate(strings.Join(strings.Fields(dec.rationale), " "), maxReasonLen),
		URLBefore: sanitizeURL(currentURL),
		ScrollY:   before.scroll,
		Tree:      before.tree,
		Tab:       before.tab,
		Class:     class.String(),
	}
	if el.Available {
		rec.Ref, rec.Role, rec.Name, rec.Origin = el.Ref, truncate(el.Role, 40), truncate(el.Name, 200), el.FrameOrigin
	}
	target := pageTarget(rec.Role, truncate(rec.Name, 80))
	switch p.tool {
	case toolClick, toolSelect:
		rec.Target = target
	case toolType:
		rec.Target = fmt.Sprintf("%d characters into %s", len([]rune(p.act.Text)), target)
	case toolPress:
		rec.Target = strings.Join(p.act.Keys, "+")
		if el.Available {
			rec.Target += " on " + target
		}
	case toolScroll:
		rec.Target = p.act.Direction
	case toolNavigate:
		rec.Target = sanitizeURL(p.act.URL)
	case toolSwitchTab:
		rec.Target = p.act.TabID
	case toolDialog:
		rec.Target = "dismiss"
		if p.act.Accept {
			rec.Target = "accept"
		}
	case toolWaitFor:
		rec.Target = truncate(p.act.WaitText, 60)
	case toolReadText:
		rec.Target = p.act.Ref
	}
	return rec
}

// pageStateOf is an observation's comparable identity. An open dialog is its
// own state, keyed by its message, since the page behind it cannot be read.
func pageStateOf(obs browser.Observation) pageState {
	ps := pageState{url: sanitizeURL(obs.URL)}
	for _, t := range obs.Tabs {
		if t.Active {
			ps.tab = t.ID
		}
	}
	if obs.Dialog != nil {
		sum := sha256.Sum256([]byte(obs.Dialog.Type + "\x00" + obs.Dialog.Message))
		ps.tree = "dialog:" + hex.EncodeToString(sum[:8])
		return ps
	}
	ps.tree = obs.TreeHash
	if ps.tree == "" {
		ps.tree = "empty"
	}
	scroll := obs.ScrollY
	ps.scroll = &scroll
	return ps
}

// pageEvidenceKind maps an element-ref tool onto the classifier's vocabulary.
func pageEvidenceKind(tool string) string {
	switch tool {
	case toolClick:
		return ActClick
	case toolType:
		return ActType
	case toolSelect:
		return ActSelect
	case toolPress:
		return ActKey
	case toolScroll:
		return ActScroll
	case toolNavigate, toolBack, toolSwitchTab:
		return ActNavigate
	case toolWaitFor:
		return ActWait
	default:
		return tool
	}
}

func pressesEnter(keys []string) bool {
	for _, k := range keys {
		if strings.EqualFold(k, "enter") || strings.EqualFold(k, "return") {
			return true
		}
	}
	return false
}

// digestOf is the part of a description the driver re-verifies.
func digestOf(el browser.ElementInfo) browser.ElementDigest {
	return browser.ElementDigest{Role: el.Role, Name: el.Name, FrameOrigin: el.FrameOrigin}
}

// sameControl reports whether two descriptions name the same control for the
// barrier's purposes: same identity and same form behavior. Nearby text may
// shift in a re-render; the class check covers what it contributes.
func sameControl(a, b browser.ElementInfo) bool {
	return a.Role == b.Role && a.Name == b.Name && a.FrameOrigin == b.FrameOrigin &&
		a.Type == b.Type && a.Href == b.Href && a.InForm == b.InForm &&
		a.SubmitsForm == b.SubmitsForm && a.FormMethod == b.FormMethod && a.FormAction == b.FormAction
}

// parseClass reads back a class recorded by EffectClass.String.
func parseClass(s string) (EffectClass, bool) {
	for c := ClassReadNavigation; c <= ClassPotentiallyConsequential; c++ {
		if c.String() == s {
			return c, true
		}
	}
	return 0, false
}

// refusalText is the step-history explanation of a not-applied act.
func refusalText(res browser.ActResult) string {
	switch res.Code {
	case browser.RefusedTargetChanged:
		return "the element changed before the action; look at the current tree"
	case browser.RefusedStaleSnapshot:
		return "the page changed before the action; look at the current tree"
	case browser.RefusedNotActionable:
		return "the element could not be acted on: " + res.Message
	case browser.RefusedDialogOpen:
		return "a dialog is open; answer it first"
	case browser.RefusedNoDialog:
		return "there is no dialog to answer"
	case browser.RefusedNavigation:
		return "the page did not load: " + res.Message
	case browser.RefusedUnreachable:
		return "the page driver was unreachable"
	default:
		if res.Message != "" {
			return res.Message
		}
		return res.Code
	}
}

func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, " ")
}

// personNotes returns every note people sent this run, oldest first, and the
// ids of those the model has not read yet. Every turn carries all of them: a
// note is standing guidance for the rest of the visit, not a one-off. A read
// that fails costs the notes for one turn, never the run.
func (d *opRun) personNotes() (bodies, unread []string) {
	notes, err := d.o.store.ListBrowserRunNotes(d.ctx, d.runID)
	if err != nil {
		d.o.logger.Warn("browserbind: read notes", "run", d.runID, "error", err)
		return nil, nil
	}
	for _, n := range notes {
		bodies = append(bodies, n.Body)
		if n.DeliveredAt == nil {
			unread = append(unread, n.ID)
		}
	}
	return bodies, unread
}
