package browserbind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// driver runs one leased browser run to a resting state. It reloads the run
// under its fence at each phase, so a takeover (fence lost) surfaces as
// ErrLeaseLost and the goroutine abandons the run to its successor.
type driver struct {
	r      *Runner
	ctx    context.Context
	token  string
	op     string
	runID  string
	taskID string

	sessionID  string
	replayRef  string
	startedAt  time.Time
	allowedFor []string
}

// run drives the state machine. Every store mutation is fenced; a lost fence
// returns ErrLeaseLost, which drive() treats as an abandonment, not a failure.
func (d *driver) run() error {
	run, err := d.r.store.GetBrowserRun(d.ctx, d.op)
	if err != nil {
		return err
	}

	// A terminal run that was leased only to emit its wake: emit and finish.
	if storage.BrowserRunTerminal(run.Status) {
		return d.emitWake(run)
	}

	switch run.Status {
	case storage.BrowserRunQueued:
		return d.start(run)
	case storage.BrowserRunStarting, storage.BrowserRunRunning:
		return d.resume(run)
	default:
		return fmt.Errorf("browserbind: run %s in unexpected status %q", d.runID, run.Status)
	}
}

// start opens the vendor session for a queued run. A cancel already requested,
// or a mandate no longer runnable, settles before any session is opened.
func (d *driver) start(run storage.BrowserRun) error {
	if done, err := d.checkStop(run); done || err != nil {
		return err
	}
	minutes, err := effectiveBrowserMinutes(d.ctx, d.r.store, run.OrgID, run.Mode, run.MaxMinutes)
	if err != nil {
		return err
	}
	run.MaxMinutes = minutes
	if _, err := d.advance(storage.BrowserRunUpdate{Status: storage.BrowserRunStarting}); err != nil {
		return err
	}

	spec := browser.StartSpec{
		SessionID:      newSessionUUID(),
		TimeoutMinutes: run.MaxMinutes,
		ViewportWidth:  run.ViewportWidth,
		ViewportHeight: run.ViewportHeight,
	}
	var revoke func()
	if len(run.AllowedDomains) > 0 && d.r.proxy == nil {
		return d.settle(storage.BrowserRunFailed, browser.RunErrSessionFailed, "egress proxy unavailable", nil)
	}
	if len(run.AllowedDomains) > 0 {
		proxyURL, rev, err := d.r.proxy.Authorize(run.ID, run.AllowedDomains)
		if err != nil {
			return d.settle(storage.BrowserRunFailed, browser.RunErrSessionFailed, "egress proxy unavailable", revoke)
		}
		spec.ProxyURL = proxyURL
		revoke = rev
	}
	d.allowedFor = run.AllowedDomains

	state, err := d.r.sessions.Start(d.ctx, spec)
	if err != nil {
		if browser.IsStartUnknown(err) {
			// A billable session may exist whose id we never learned; never
			// re-create. It self-cleans at the vendor timeout.
			return d.settle(storage.BrowserRunIndeterminate, browser.RunErrSessionStartUnknown,
				"session creation outcome unknown", revoke)
		}
		return d.settle(storage.BrowserRunFailed, browser.RunErrSessionFailed, "could not open session", revoke)
	}
	d.sessionID = state.ID
	d.replayRef = state.ReplayRef
	d.startedAt = d.r.clock.Now().UTC()

	if _, err := d.advance(storage.BrowserRunUpdate{
		Status: storage.BrowserRunRunning, ProviderSessionID: state.ID,
		SessionReplayRef: state.ReplayRef, StartedAt: &d.startedAt,
	}); err != nil {
		d.release(revoke)
		return err
	}
	return d.loop(run, revoke)
}

// resume reclaims a run whose previous holder's lease expired. It reconciles
// the last unresolved step by observation before driving further, and settles
// if the session has since died.
func (d *driver) resume(run storage.BrowserRun) error {
	minutes, err := effectiveBrowserMinutes(d.ctx, d.r.store, run.OrgID, run.Mode, run.MaxMinutes)
	if err != nil {
		return err
	}
	run.MaxMinutes = minutes
	if run.ProviderSessionID == "" {
		// starting with no session captured: the create outcome is unknown.
		return d.settle(storage.BrowserRunIndeterminate, browser.RunErrSessionStartUnknown,
			"prior session id was never recorded", nil)
	}
	d.sessionID = run.ProviderSessionID
	d.replayRef = run.SessionReplayRef
	if run.StartedAt != nil {
		d.startedAt = *run.StartedAt
	} else {
		d.startedAt = run.CreatedAt
	}
	d.allowedFor = run.AllowedDomains

	state, err := d.r.sessions.Get(d.ctx, d.sessionID)
	if err != nil || !state.Live {
		steps := run.StepsTaken
		if steps > 0 {
			return d.settle(storage.BrowserRunIndeterminate, browser.RunErrSessionFailed,
				"session ended during a takeover with steps outstanding", nil)
		}
		return d.settle(storage.BrowserRunFailed, browser.RunErrSessionFailed, "session ended before any step", nil)
	}
	if err := d.reconcileLast(state); err != nil {
		return err
	}
	return d.loop(run, nil)
}

// reconcileLast settles the run's newest unresolved step by observation. It
// never re-dispatches: an interrupted act may have landed, so the honest
// outcome is a verdict from the fresh state, defaulting to unknown.
func (d *driver) reconcileLast(state browser.SessionState) error {
	step, err := d.r.store.GetLastUnresolvedBrowserRunStep(d.ctx, d.op)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	verdict := d.r.reason.Reconcile(d.ctx, reconcileInput{
		operationID: d.op, step: step, currentURL: state.CurrentURL,
	})
	_, err = d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
		Status: storage.BrowserStepResolved, Resolution: verdict, URLAfter: sanitizeURL(state.CurrentURL),
		Error: "reconciled by observation after takeover",
	})
	return err
}

// loop is the observe→reason→claim→act→settle cycle. It re-checks the live
// mandate and refreshes authority before every step, enforces bounds on claim
// count and wall clock, and translates the reasoner's decision into one fenced
// step.
func (d *driver) loop(run storage.BrowserRun, revoke func()) error {
	for {
		if d.ctx.Err() != nil {
			return d.ctx.Err()
		}
		fresh, err := d.r.store.GetBrowserRun(d.ctx, d.op)
		if err != nil {
			d.release(revoke)
			return err
		}
		if done, err := d.checkStop(fresh); err != nil {
			d.release(revoke)
			return err
		} else if done {
			d.release(revoke)
			return nil
		}
		auth, err := d.liveAuthority(fresh)
		if err != nil {
			d.release(revoke)
			return err
		}
		if !auth.Runnable {
			code := browser.RunErrCanceled
			if auth.Revoked {
				code = browser.RunErrMandateRevoked
			}
			return d.settle(storage.BrowserRunCanceled, code, "mandate no longer authorizes this run", revoke)
		}

		if fresh.StepsTaken >= fresh.MaxSteps {
			return d.settle(storage.BrowserRunFailed, browser.RunErrMaxSteps, "step budget exhausted", revoke)
		}
		minutes, err := effectiveBrowserMinutes(d.ctx, d.r.store, fresh.OrgID, fresh.Mode, fresh.MaxMinutes)
		if err != nil {
			d.release(revoke)
			return err
		}
		if d.r.clock.Now().UTC().After(d.startedAt.Add(time.Duration(minutes) * time.Minute)) {
			return d.settle(storage.BrowserRunFailed, browser.RunErrMaxMinutes, "time budget exhausted", revoke)
		}

		state, obs, err := d.observe(fresh)
		if err != nil {
			return d.settle(storage.BrowserRunFailed, browser.RunErrSessionFailed, "observation failed", revoke)
		}
		if !hostAllowed(state.CurrentURL, d.allowedFor) {
			return d.settle(storage.BrowserRunFailed, browser.RunErrDomainBlocked, "navigated outside allowed domains", revoke)
		}

		decision, err := d.r.reason.Decide(d.ctx, decideInput{
			run: fresh, authority: auth, obs: obs, currentURL: state.CurrentURL,
		})
		if err != nil {
			// The public summary stays generic; the cause (model routing, quota,
			// a provider refusal) is only diagnosable from this line.
			d.r.logger.Warn("browserbind: reasoner failed", "run", d.runID, "model", fresh.Model, "error", err)
			return d.settle(storage.BrowserRunFailed, browser.RunErrModelError, "reasoner unavailable", revoke)
		}

		settled, err := d.applyDecision(fresh, auth, decision, state.CurrentURL, revoke)
		if err != nil || settled {
			return err
		}
	}
}

// applyDecision executes one reasoner decision. A control decision settles the
// run; a computer action claims a step (fenced, budget-consuming), dispatches
// it, and records the outcome. Returns settled=true when the run reached a
// resting state.
func (d *driver) applyDecision(run storage.BrowserRun, auth TaskAuthority, dec decision, currentURL string, revoke func()) (bool, error) {
	switch dec.kind {
	case decisionDone:
		return true, d.settle(storage.BrowserRunCompleted, "", dec.summary, revoke)
	case decisionFail:
		return true, d.settle(storage.BrowserRunFailed, browser.RunErrAgentFailed, dec.summary, revoke)
	case decisionRequestInput:
		return true, d.settle(storage.BrowserRunWaitingInput, "", dec.summary, revoke)
	case decisionProtocol:
		return true, d.settle(storage.BrowserRunFailed, browser.RunErrModelProtocol, dec.summary, revoke)
	case decisionAct:
		return d.executeStep(run, auth, dec, currentURL)
	case decisionProtectedFill, decisionProtectedUpload:
		return d.executeProtectedStep(run, auth, dec, currentURL, revoke)
	default:
		return true, d.settle(storage.BrowserRunFailed, browser.RunErrModelProtocol, "empty decision", revoke)
	}
}

func (d *driver) executeProtectedStep(run storage.BrowserRun, auth TaskAuthority, dec decision, currentURL string, revoke func()) (bool, error) {
	params := map[string]any{
		"alias": dec.alias, "element_handle": dec.element,
	}
	if dec.semantic != "" {
		params["semantic"] = dec.semantic
	}
	actionName := "browser.protected_fill"
	stepKind := "protected_fill"
	if dec.kind == decisionProtectedUpload {
		actionName = "browser.protected_upload"
		stepKind = "protected_upload"
	}
	action := shadway.Action{Name: actionName, Params: params, Reason: dec.rationale}

	step, err := d.r.store.ClaimBrowserRunStep(d.ctx, d.op, d.token, storage.NewBrowserRunStep{
		ActionKind: stepKind, ActionParams: protectedStepParams(dec),
		ModelRationale: dec.rationale, URLBefore: sanitizeURL(currentURL),
		AuthorityVersion: fmt.Sprintf("%d", auth.Version),
	})
	if err != nil {
		return false, err
	}
	childOp := fmt.Sprintf("%s:%d:disclose", d.op, step.StepIndex)
	record := func(kind agent.EventKind, verdict shadway.Verdict, reason, resultRef string) error {
		ev := agent.Event{ID: childOp + ":" + string(kind), Kind: kind, Action: action,
			Decision: shadway.Decision{Verdict: verdict, Reason: reason, MandateVersion: auth.Version}}
		if resultRef != "" {
			ev.Result = &shadway.Result{OK: true, Proof: resultRef}
		}
		return d.r.recorder.Record(d.ctx, run.TaskID, ev)
	}
	settleNotApplied := func(reason string) error {
		_, err := d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
			Status: storage.BrowserStepResolved, Resolution: storage.BrowserStepNotApplied, Error: reason,
		})
		return err
	}

	if !slices.Contains(run.ProtectedAliases, dec.alias) {
		if err := record(agent.EventActionDenied, shadway.Deny, "protected_alias_not_allowed", ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected alias is not allowed for this run")
	}
	if d.r.disclosure == nil {
		if err := record(agent.EventActionDenied, shadway.Deny, "protected_disclosure_unavailable", ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected disclosure unavailable")
	}
	// Blob upload requires a blob-slot resolver and a vendor file-input sink.
	// Neither exists on the current browser port, so refuse before resolving or
	// materializing the alias. The proposal remains auditable and cannot leak.
	if dec.kind == decisionProtectedUpload {
		if err := record(agent.EventActionDenied, shadway.Deny, "protected_upload_sink_unavailable", ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected upload sink unavailable")
	}

	// DOM-bound fill: the target must exist in a fresh snapshot, be an editable
	// visible field in the frame origin the disclosure will be authorized for,
	// and still look like what the reasoner claimed. No snapshot means no fill —
	// pixel evidence cannot bind a node, so there is deliberately no bbox
	// fallback for the fill target.
	snapshot, err := d.r.sessions.DOMSnapshot(d.ctx, d.sessionID)
	if err != nil {
		if err := record(agent.EventActionDenied, shadway.Deny, "protected_dom_unavailable", ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected fill requires a DOM snapshot")
	}
	el, drift := fillTarget(snapshot, dec, currentURL)
	if drift != "" {
		if err := record(agent.EventActionDenied, shadway.Deny, drift, ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("fill target failed DOM validation: " + drift)
	}

	resolved, ok, err := d.r.disclosure.ResolveAlias(d.ctx, run.TaskID, dec.alias)
	if err != nil {
		return false, err
	}
	if !ok {
		if err := record(agent.EventActionDenied, shadway.Deny, "protected_alias_unresolved", ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected alias no longer resolves")
	}
	// The destination is the verified frame origin of the DOM node the value
	// will land in, not the top page's URL — a cross-origin frame is a
	// different counterparty and fillTarget already refused it.
	intent := protecteddata.DisclosureIntent{
		ValueID: resolved.ValueID, MandateID: auth.MandateID, TaskID: run.TaskID,
		ParentOperationID: d.op, ChildOperationID: childOp, Capability: "browser",
		Sink: protecteddata.SinkBrowserField, Destination: el.FrameOrigin,
		Field: protectedFieldBinding(dec), Projection: protecteddata.ProjectionFull,
	}
	decision, err := d.r.disclosure.Authorize(d.ctx, intent, auth.Principal)
	if err != nil {
		return false, err
	}
	switch decision.Outcome {
	case runtimeadapt.DisclosureDenied:
		if err := record(agent.EventActionDenied, shadway.Deny, decision.Reason, ""); err != nil {
			return false, err
		}
		return false, settleNotApplied("protected disclosure denied")
	case runtimeadapt.DisclosureNeedsApproval:
		if err := record(agent.EventActionDenied, shadway.Pause, decision.Reason, ""); err != nil {
			return false, err
		}
		if err := settleNotApplied("protected disclosure requires approval"); err != nil {
			return false, err
		}
		return true, d.settle(storage.BrowserRunWaitingInput, "", "Approval is required to fill protected data into this site.", revoke)
	case runtimeadapt.DisclosureAuthorized:
	default:
		return false, errors.New("browserbind: protected broker returned unknown outcome")
	}

	// Driver-owned focus: click the verified node's center so the keystrokes
	// land in the node the DOM check bound, not wherever the reasoner last
	// left the caret. Nothing is materialized yet, so an ambiguous click
	// settles the step indeterminate with nothing disclosed.
	if err := d.r.sessions.Act(d.ctx, d.sessionID, browser.Act{
		Kind: browser.ActClick, X: el.X + el.W/2, Y: el.Y + el.H/2,
	}); err != nil {
		if browser.IsIndeterminate(err) {
			_, settleErr := d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
				Status: storage.BrowserStepIndeterminate, Error: "focus click outcome unknown",
			})
			return false, settleErr
		}
		return false, settleNotApplied("could not focus the fill target")
	}

	// The durable sensitive bit goes on BEFORE the plaintext can reach the
	// page: from here on, whoever drives this run — this process or a takeover
	// — must treat raw screenshots as potentially value-bearing.
	if err := d.r.store.MarkBrowserRunSensitive(d.ctx, d.op, d.token); err != nil {
		return false, err
	}

	plaintext, err := d.r.disclosure.Materialize(d.ctx, decision.AuthorizationID)
	if err != nil {
		return false, err
	}
	defer plaintext.Clear()
	if err := d.r.sessions.ProtectedFill(d.ctx, d.sessionID, plaintext); err != nil {
		if browser.IsIndeterminate(err) {
			if markErr := d.r.disclosure.MarkUnknown(d.ctx, decision.AuthorizationID); markErr != nil {
				return false, markErr
			}
			if recErr := record(agent.EventActionDisclosed, shadway.Allow, "delivery_unknown", "protected://authorization/"+decision.AuthorizationID); recErr != nil {
				return false, recErr
			}
			_, settleErr := d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
				Status: storage.BrowserStepIndeterminate, Error: "protected fill outcome unknown",
			})
			return false, settleErr
		}
		return false, settleNotApplied("protected fill failed")
	}
	if err := d.r.disclosure.MarkDelivered(d.ctx, decision.AuthorizationID); err != nil {
		return false, err
	}
	if err := record(agent.EventActionDisclosed, shadway.Allow, "protected_disclosure_delivered", "protected://authorization/"+decision.AuthorizationID); err != nil {
		return false, err
	}
	_, err = d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
		Status: storage.BrowserStepResolved, Resolution: storage.BrowserStepApplied,
	})
	return false, err
}

func protectedStepParams(dec decision) []byte {
	m := map[string]any{"kind": "protected_fill", "alias": dec.alias, "element_handle": dec.element}
	if dec.kind == decisionProtectedUpload {
		m["kind"] = "protected_upload"
	}
	if dec.semantic != "" {
		m["semantic"] = dec.semantic
	}
	raw, _ := json.Marshal(m)
	return raw
}

func protectedFieldBinding(dec decision) string {
	raw, _ := json.Marshal(struct {
		ElementHandle string `json:"element_handle"`
		Semantic      string `json:"semantic"`
	}{ElementHandle: dec.element, Semantic: dec.semantic})
	return string(raw)
}

func pageOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// executeStep claims the step (deriving its index and consuming budget under
// the fence), dispatches the act, and settles the step by its outcome. It
// never re-dispatches: an indeterminate act is left for the next iteration's
// observation to reconcile.
func (d *driver) executeStep(run storage.BrowserRun, auth TaskAuthority, dec decision, currentURL string) (bool, error) {
	step, err := d.r.store.ClaimBrowserRunStep(d.ctx, d.op, d.token, storage.NewBrowserRunStep{
		ActionKind: string(dec.act.Kind), ActionParams: redactAct(dec.act),
		ModelRationale: dec.rationale, URLBefore: sanitizeURL(currentURL),
		AuthorityVersion: fmt.Sprintf("%d", auth.Version),
	})
	if err != nil {
		return false, err
	}

	for _, act := range expandAct(dec.act) {
		if err := d.r.sessions.Act(d.ctx, d.sessionID, act); err != nil {
			if browser.IsIndeterminate(err) {
				_, sErr := d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
					Status: storage.BrowserStepIndeterminate, Error: "act outcome unknown",
				})
				return false, sErr
			}
			// Definitive failure: the act did not take. Record it and let the
			// model see the error next turn.
			_, sErr := d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
				Status: storage.BrowserStepResolved, Resolution: storage.BrowserStepNotApplied,
				Error: truncate(err.Error(), 240),
			})
			return false, sErr
		}
	}
	_, err = d.r.store.SettleBrowserRunStep(d.ctx, d.op, d.token, step.StepIndex, storage.BrowserStepOutcome{
		Status: storage.BrowserStepResolved, Resolution: storage.BrowserStepApplied,
	})
	return false, err
}

// observe captures the page URL and, depending on the run's durable sensitive
// state, either the raw frame or a sanitized observation.
func (d *driver) observe(run storage.BrowserRun) (browser.SessionState, observation, error) {
	state, err := d.r.sessions.Get(d.ctx, d.sessionID)
	if err != nil {
		return browser.SessionState{}, observation{}, err
	}
	if !state.Live {
		return browser.SessionState{}, observation{}, errors.New("session not live")
	}
	if run.Sensitive {
		return state, d.observeSensitive(), nil
	}
	shot, err := d.r.sessions.Screenshot(d.ctx, d.sessionID)
	if err != nil {
		return browser.SessionState{}, observation{}, err
	}
	return state, observation{screenshot: shot}, nil
}

// maxSensitivePageText bounds the DOM text handed to the model in sensitive
// mode, so a pathological page cannot flood the reasoner's context.
const maxSensitivePageText = 4000

// observeSensitive builds a sensitive run's observation without ever fetching
// a frame it cannot prove clean. The proof runs on the DOM text: only when the
// leak guard finds no value-shaped or registered content does the driver fetch
// pixels, and then only with every editable field painted over (defense in
// depth — the DOM text is the evidence, the masks cover what the text cannot
// see, like a value mid-render). Every failure degrades toward withholding,
// never toward a raw frame.
func (d *driver) observeSensitive() observation {
	snap, err := d.r.sessions.DOMSnapshot(d.ctx, d.sessionID)
	if err != nil {
		return observation{withheld: true}
	}
	if d.r.leak == nil {
		// No leak guard wired: the taint proof cannot run, so nothing resumes.
		return observation{withheld: true}
	}
	if err := d.r.leak.CheckModelRequest(d.ctx, []string{snap.Text}); err != nil {
		return observation{withheld: true}
	}
	obs := observation{pageText: truncate(snap.Text, maxSensitivePageText)}
	shot, err := d.r.sessions.Screenshot(d.ctx, d.sessionID)
	if err != nil {
		return obs
	}
	img, err := protecteddata.Sanitize(shot.PNG, editableMasks(snap))
	if err != nil {
		// A frame the sanitizer refuses stays text-only.
		return obs
	}
	obs.sanitized = &img
	return obs
}

// editableMasks collects the viewport bounds of every editable element — the
// regions a protected value could be rendered in — for the sanitizer.
func editableMasks(snap browser.DOMSnapshot) []protecteddata.Rect {
	var masks []protecteddata.Rect
	for _, el := range snap.Elements {
		if el.Editable && el.W > 0 && el.H > 0 {
			masks = append(masks, protecteddata.Rect{X: el.X, Y: el.Y, W: el.W, H: el.H})
		}
	}
	return masks
}

// fillTarget resolves a protected-fill proposal against a fresh DOM snapshot
// and returns the bound element, or a non-empty drift reason when the page no
// longer matches what the reasoner proposed against. Any drift means no fill;
// the reasoner sees the reason and decides again from a fresh observation.
func fillTarget(snap browser.DOMSnapshot, dec decision, currentURL string) (browser.DOMElement, string) {
	el, ok := snap.FindElement(dec.element)
	if !ok {
		return browser.DOMElement{}, "protected_element_missing"
	}
	if !el.Visible || el.W <= 0 || el.H <= 0 {
		return browser.DOMElement{}, "protected_element_not_visible"
	}
	if !el.Editable {
		return browser.DOMElement{}, "protected_element_not_editable"
	}
	origin := pageOrigin(currentURL)
	if origin == "" || el.FrameOrigin != origin {
		// A field in a cross-origin frame is a different counterparty than the
		// page the run is looking at; it never receives a top-origin disclosure.
		return browser.DOMElement{}, "protected_frame_origin_mismatch"
	}
	if !semanticMatches(dec.semantic, el) {
		return browser.DOMElement{}, "protected_semantic_drift"
	}
	return el, ""
}

// semanticMatches checks the reasoner's claimed field semantic against the
// node's accessibility record. Heuristic defense in depth behind the
// structural checks: a swapped-in field that no longer resembles the claim —
// no shared token across its name, role, and input type — is drift, not a
// legitimate fill target.
func semanticMatches(semantic string, el browser.DOMElement) bool {
	haystack := strings.ToLower(el.Name + " " + el.Role + " " + el.InputType)
	for _, tok := range strings.FieldsFunc(strings.ToLower(semantic), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		if len(tok) < 2 {
			continue
		}
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

// settle drives the run to a resting state, records provider usage, releases
// the session and proxy credential, emits the wake, and marks it emitted — all
// fenced.
func (d *driver) settle(status, code, summary string, revoke func()) error {
	d.release(revoke)

	var seconds int
	if !d.startedAt.IsZero() {
		seconds = int(d.r.clock.Now().UTC().Sub(d.startedAt).Seconds())
	}
	run, err := d.advance(storage.BrowserRunUpdate{
		Status: status, ErrorCode: code, ResultSummary: resultText(summary),
		SessionReplayRef: d.replayRef, SessionSeconds: seconds,
		FinishedAt: ptrTime(d.r.clock.Now().UTC()),
	})
	if err != nil {
		return err
	}
	if !d.startedAt.IsZero() {
		recordBrowserTime(d.ctx, d.r.store, d.r.logger, browserSegment{
			key: run.OperationID, orgID: run.OrgID, mode: run.Mode, runID: run.ID,
			start: d.startedAt, end: d.r.clock.Now().UTC(),
		})
	}
	d.recordCost(run, seconds)
	return d.emitWake(run)
}

// emitWake routes the run's terminal signal to its task and marks the wake
// emitted, so the sweep stops reclaiming the settled row. Both are fenced /
// idempotent, so a crash between them is retried on the next sweep.
func (d *driver) emitWake(run storage.BrowserRun) error {
	kind, source := signalKind(run.Status), "browser"
	payload := map[string]any{"browser_run": run.ID, "status": run.Status}
	if run.ErrorCode != "" {
		payload["error_code"] = run.ErrorCode
	}
	if run.ResultSummary != "" {
		payload["result_summary"] = run.ResultSummary
	}
	err := d.r.signals.Route(d.ctx, signals.Signal{
		Source: source, SignalID: run.OperationID + ":" + run.Status,
		Capability: "browser", Kind: kind, TaskID: run.TaskID,
		Payload: payload, Proof: "browser://run/" + run.ID,
		OccurredAt: d.r.clock.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return d.r.store.MarkBrowserRunWakeEmitted(d.ctx, d.op, d.token)
}

// recordCost marks the provider cost unknown until provider evidence supplies
// an amount. Session duration is retained on the run; it is not a dollar rate.
func (d *driver) recordCost(run storage.BrowserRun, seconds int) {
	if seconds <= 0 {
		return
	}
	err := d.r.store.RecordProviderCost(d.ctx, storage.ProviderCost{
		OperationID: run.OperationID + ":cost", OrgID: run.OrgID, Mode: run.Mode,
		Provider: "browser", Kind: "browser_session_seconds",
		Unknown: true, Currency: "USD", // Duration is not a provider dollar amount.
		OccurredAt: d.r.clock.Now().UTC(),
	})
	if err != nil {
		d.r.logger.Warn("browserbind: record provider cost", "run", run.ID, "error", err)
	}
}

// checkStop reports whether a durable cancel request has settled the run. A
// queued/starting run canceled before its session opens settles here.
func (d *driver) checkStop(run storage.BrowserRun) (bool, error) {
	if run.CancelRequestedAt == nil {
		return false, nil
	}
	return true, d.settle(storage.BrowserRunCanceled, browser.RunErrCanceled, "canceled by request", nil)
}

// liveAuthority consults the task guard, refreshing the constraints the next
// step acts under.
func (d *driver) liveAuthority(run storage.BrowserRun) (TaskAuthority, error) {
	if d.r.guard == nil {
		// No guard wired: fall back to the claim-time snapshot. Runnable, since
		// nothing can report otherwise.
		return TaskAuthority{Runnable: true, Prohibitions: run.Prohibitions, MaxSpendMinor: run.MaxSpendMinor}, nil
	}
	return d.r.guard.Check(d.ctx, run.TaskID)
}

func (d *driver) advance(u storage.BrowserRunUpdate) (storage.BrowserRun, error) {
	return d.r.store.AdvanceBrowserRun(d.ctx, d.op, d.token, u)
}

// release best-effort tears down the vendor session and revokes the proxy
// credential. Failures are logged, never fatal — the session self-cleans at
// its vendor timeout.
func (d *driver) release(revoke func()) {
	if revoke != nil {
		revoke()
	}
	if d.sessionID == "" {
		return
	}
	if err := d.r.sessions.Release(context.WithoutCancel(d.ctx), d.sessionID); err != nil {
		d.r.logger.Warn("browserbind: release session", "run", d.runID, "error", err)
	}
	d.sessionID = ""
}

// --- helpers ------------------------------------------------------------------

// signalKind maps a terminal run status to its public signal kind. canceled and
// indeterminate are distinct kinds, never collapsed into failed.
func signalKind(status string) string {
	switch status {
	case storage.BrowserRunCompleted:
		return browser.KindRunCompleted
	case storage.BrowserRunCanceled:
		return browser.KindRunCanceled
	case storage.BrowserRunIndeterminate:
		return browser.KindRunUnknown
	case storage.BrowserRunWaitingInput:
		return browser.KindInputRequired
	default:
		return browser.KindRunFailed
	}
}

// hostAllowed is the defense-in-depth host check that runs even with the proxy:
// an empty allowlist permits anything, else the current page's host must match.
func hostAllowed(currentURL string, domains []string) bool {
	if len(domains) == 0 || currentURL == "" {
		return true
	}
	u, err := url.Parse(currentURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// sanitizeURL strips the query and fragment (tokens ride there) before a URL
// rests anywhere.
func sanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// truncate cuts s to at most n bytes without splitting a character. A cut
// through a multi-byte character leaves invalid UTF-8, which Postgres refuses
// to store, so a plain byte slice could fail the write it was bounding.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// maxResult bounds a run's result: what the browsing agent reports when it
// finishes, fails, or asks for input. It is what the job plans its next step
// from, so it is sized for page content read back verbatim (a few comments,
// a table), not a status line.
const maxResult = 8000

// resultText bounds a run's result for the job. A result that does not fit
// is cut at a line or sentence and says so, with how much was left out: a
// silent cut mid-word reads as a run that broke off, and the job runs the
// browser again to get what it already has.
func resultText(s string) string {
	if len(s) <= maxResult {
		return s
	}
	body := truncate(s, maxResult-120)
	if i := strings.LastIndexByte(body, '\n'); i > len(body)/2 {
		body = body[:i]
	} else if i := strings.LastIndex(body, ". "); i > len(body)/2 {
		body = body[:i+1]
	}
	return fmt.Sprintf("%s\n\n[The browsing agent's report was longer than Shadway keeps; %d more characters were left out here.]",
		strings.TrimRight(body, " \n"), utf8.RuneCountInString(s[len(body):]))
}

func ptrTime(t time.Time) *time.Time { return &t }
