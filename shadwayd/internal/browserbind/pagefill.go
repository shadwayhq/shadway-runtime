package browserbind

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Protected fills on the element-ref path. The model proposes an alias and a
// field by ref and never sees the value. The runtime checks the field, asks
// the disclosure broker to authorize that value for that field's own frame
// origin, marks the run sensitive, and only then materializes the value and
// hands it to the driver, which re-verifies the field before filling it.
//
// The destination is the field's frame origin, not the page's: a card field in
// a payment processor's iframe is a disclosure to the processor, and the
// broker's consent rules decide whether that processor may receive it.

// executePageProtectedFill runs one protected_fill proposal.
func (d *opRun) executePageProtectedFill(run storage.BrowserRun, auth TaskAuthority, dec decision, obs browser.Observation, revoke func()) (bool, error) {
	el, ok, settled, err := d.resolveTarget(obs, dec.page, revoke)
	if !ok {
		return settled, err
	}
	d.refusals = 0

	rec := stepRecord{
		Kind: toolProtectedFill, Target: pageTarget(truncate(el.Role, 40), truncate(el.Name, 80)),
		Reason:    truncate(strings.Join(strings.Fields(dec.rationale), " "), maxReasonLen),
		URLBefore: sanitizeURL(obs.URL), ScrollY: d.seen.scroll, Tree: d.seen.tree, Tab: d.seen.tab,
		Ref: el.Ref, Role: truncate(el.Role, 40), Name: truncate(el.Name, 80),
		Class: ClassFormPreparation.String(), Alias: dec.alias,
	}
	params, _ := json.Marshal(rec)
	// The disclosure broker, not the commit barrier, rules on a protected
	// fill: it is a disclosure of one value to one field, authorized below.
	eff, settled, err := d.claimAuthorized(toolProtectedFill, params)
	if err != nil || settled {
		return settled, err
	}
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return false, err
	}

	childOp := fmt.Sprintf("%s:%d:disclose", d.h.Op().ID, eff.EffectIndex)
	action := shadway.Action{
		Name:   "browser.protected_fill",
		Params: map[string]any{"alias": dec.alias, "element_handle": el.Ref, "semantic": dec.semantic},
		Reason: dec.rationale,
	}
	record := func(kind agent.EventKind, verdict shadway.Verdict, reason, resultRef string) error {
		ev := agent.Event{ID: childOp + ":" + string(kind), Kind: kind, Action: action,
			Decision: shadway.Decision{Verdict: verdict, Reason: reason, MandateVersion: auth.Version}}
		if resultRef != "" {
			ev.Result = &shadway.Result{OK: true, Proof: resultRef}
		}
		return d.o.recorder.Record(d.ctx, run.TaskID, ev)
	}
	deny := func(reason, detail string) (bool, error) {
		if err := record(agent.EventActionDenied, shadway.Deny, reason, ""); err != nil {
			return false, err
		}
		return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, detail)
	}

	if !slices.Contains(run.ProtectedAliases, dec.alias) {
		return deny("protected_alias_not_allowed", "protected alias is not allowed for this run")
	}
	if d.o.disclosure == nil {
		return deny("protected_disclosure_unavailable", "protected disclosure unavailable")
	}
	if drift := fillDrift(el, dec.semantic); drift != "" {
		return deny(drift, "fill target failed validation: "+drift)
	}
	resolved, ok, err := d.o.disclosure.ResolveAlias(d.ctx, run.TaskID, dec.alias)
	if err != nil {
		return false, err
	}
	if !ok {
		return deny("protected_alias_unresolved", "protected alias no longer resolves")
	}
	decision, err := d.o.disclosure.Authorize(d.ctx, protecteddata.DisclosureIntent{
		ValueID: resolved.ValueID, MandateID: auth.MandateID, TaskID: run.TaskID,
		ParentOperationID: d.h.Op().ID, ChildOperationID: childOp, Capability: "browser",
		Sink: protecteddata.SinkBrowserField, Destination: el.FrameOrigin,
		Field: protectedFieldBinding(dec), Projection: protecteddata.ProjectionFull,
	}, auth.Principal)
	if err != nil {
		return false, err
	}
	switch decision.Outcome {
	case runtimeadapt.DisclosureDenied:
		return deny(decision.Reason, "protected disclosure denied")
	case runtimeadapt.DisclosureNeedsApproval:
		if err := record(agent.EventActionDenied, shadway.Pause, decision.Reason, ""); err != nil {
			return false, err
		}
		if err := d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "protected disclosure requires approval"); err != nil {
			return false, err
		}
		return true, d.awaitInput(run, "Approval is required to fill protected data into "+el.FrameOrigin+".", revoke)
	case runtimeadapt.DisclosureAuthorized:
	default:
		return false, errors.New("browserbind: protected broker returned unknown outcome")
	}

	// The durable sensitive bit goes on before the plaintext can reach the
	// page: from here on, whoever drives this run treats its page content as
	// potentially value-bearing.
	if err := d.o.store.MarkOperationBrowserRunSensitive(d.ctx, d.execKey); err != nil {
		return false, err
	}
	d.sensitive = true

	plaintext, err := d.o.disclosure.Materialize(d.ctx, decision.AuthorizationID)
	if err != nil {
		return false, err
	}
	defer plaintext.Clear()
	res, err := d.o.pages.FillProtected(d.ctx, d.lease, browser.Target{
		SnapshotID: obs.SnapshotID, Ref: el.Ref, Expect: digestOf(el),
	}, plaintext)
	proof := "protected://authorization/" + decision.AuthorizationID
	if (err != nil && browser.IsActIndeterminate(err)) || (err == nil && res.Outcome == browser.OutcomeIndeterminate) {
		if err := d.o.disclosure.MarkUnknown(d.ctx, decision.AuthorizationID); err != nil {
			return false, err
		}
		if err := record(agent.EventActionDisclosed, shadway.Allow, "delivery_unknown", proof); err != nil {
			return false, err
		}
		return false, d.h.SettleEffect(d.ctx, storage.EffectSettle{
			EffectIndex: eff.EffectIndex, Status: storage.EffectIndeterminate, Error: "protected fill outcome unknown",
		})
	}
	if err != nil || res.Outcome != browser.OutcomeApplied {
		// The driver refused before typing (the field changed or could not
		// be filled): nothing was delivered.
		d.obs = res.Observation
		return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "protected fill failed: "+refusalText(res))
	}
	if err := d.o.disclosure.MarkDelivered(d.ctx, decision.AuthorizationID); err != nil {
		return false, err
	}
	if err := record(agent.EventActionDisclosed, shadway.Allow, "protected_disclosure_delivered", proof); err != nil {
		return false, err
	}
	d.obs = res.Observation
	d.recordStep(run, obs.URL)
	return false, d.settleStep(eff.EffectIndex, storage.ResolutionApplied, "")
}

// resolveTarget describes a ref act's element and checks the model's copy of
// its role and name, before anything is claimed. ok is false when the turn
// ended here instead: refused (the model is told why next turn, and the loop
// continues) or settled (settled is true and the loop stops).
func (d *opRun) resolveTarget(obs browser.Observation, p pageDecision, revoke func()) (el browser.ElementInfo, ok, settled bool, err error) {
	if obs.SnapshotID == "" {
		settled, err = d.refuse(revoke, "The page has no live element tree while a dialog is open. Answer the dialog first.")
		return el, false, settled, err
	}
	got, err := d.o.pages.Describe(d.ctx, d.lease, obs.SnapshotID, p.act.Ref)
	if browser.IsSlow(err) {
		// A slow page is the browser's problem, not the model's aim: ask once
		// more, then take the turn again without counting it against the model.
		got, err = d.o.pages.Describe(d.ctx, d.lease, obs.SnapshotID, p.act.Ref)
		if browser.IsSlow(err) {
			d.slowTurns++
			if d.slowTurns >= maxRefusals {
				return el, false, true, d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The website kept taking too long to answer, so Shadway stopped.", revoke)
			}
			d.note = "The page was slow to answer just now. Look again and continue."
			return el, false, false, nil
		}
	}
	d.slowTurns = 0
	switch {
	case browser.IsLeaseLost(err):
		return el, false, true, err
	case browser.IsStaleSnapshot(err), browser.IsTargetGone(err), browser.IsUnknownRef(err):
		settled, err = d.refuse(revoke, fmt.Sprintf("Ref %s is not on the current page. Use a ref from the tree you were just shown.", p.act.Ref))
		return el, false, settled, err
	case err != nil:
		d.o.logger.Error("browserbind: describe target", "run", d.runID, "session", d.sessionID, "ref", p.act.Ref, "error", err)
		return el, false, true, d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser stopped responding. This is a Shadway problem, not the website.", revoke)
	}
	if !targetMatches(p.role, p.name, got) {
		settled, err = d.refuse(revoke, fmt.Sprintf("Ref %s is %s, not %s. Copy the role and name exactly from the tree.",
			p.act.Ref, pageTarget(got.Role, got.Name), pageTarget(p.role, p.name)))
		return el, false, settled, err
	}
	return got, true, false, nil
}

// fillDrift checks a protected-fill target and returns a denial reason, or ""
// when the field may receive the value. There is deliberately no
// same-origin rule: a cross-origin field is authorized against its own frame
// origin by the broker. An opaque origin (a sandboxed or srcdoc frame) names
// no counterparty and is refused.
func fillDrift(el browser.ElementInfo, semantic string) string {
	switch {
	case !el.Visible:
		return "protected_element_not_visible"
	case !el.Editable:
		return "protected_element_not_editable"
	case el.FrameOrigin == "" || el.FrameOrigin == "null":
		return "protected_frame_origin_opaque"
	case !semanticMatchesElement(semantic, el):
		return "protected_semantic_drift"
	default:
		return ""
	}
}

// semanticMatchesElement is semanticMatches over a ref description: the
// claimed field semantic must share a token with the field's name, role, or
// input type.
func semanticMatchesElement(semantic string, el browser.ElementInfo) bool {
	return semanticMatches(semantic, browser.DOMElement{Name: el.Name, Role: el.Role, InputType: el.Type})
}

// guardSensitive proves a sensitive run's observation clean before the model
// sees it. browserd already redacts every editable value; the leak guard is
// the second check, over everything read from the page. Any doubt withholds
// the tree rather than send it.
func (d *opRun) guardSensitive(obs browser.Observation) (browser.Observation, bool) {
	texts := []string{obs.Tree, obs.Title}
	if obs.Dialog != nil {
		texts = append(texts, obs.Dialog.Message)
	}
	if d.o.leak != nil && d.o.leak.CheckModelRequest(d.ctx, texts) == nil {
		return obs, false
	}
	obs.Tree, obs.Title = "", ""
	if obs.Dialog != nil {
		obs.Dialog.Message = "(withheld)"
	}
	return obs, true
}
