package browserbind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// OpDriver drives a browser run as a durable operation. It is the browser loop
// rebuilt on the generic operation runtime: the operation row owns the lifecycle,
// the wake, and the step ledger (operation_effects), while the browser_runs row
// stays the typed store for bounds and session state and backs the public run
// view. One OpDriver is registered with the operation runner and drives every
// browser.run operation; per-run state lives in an opRun the driver builds each
// time it is leased.
type OpDriver struct {
	sessions browser.Sessions
	// pages is the element-ref page driver. Set, runs observe accessibility
	// trees and act by ref; nil, they act on screenshot coordinates.
	pages  browser.Pages
	reason *reasoner
	proxy  ProxyAuthorizer
	// disclosure brokers protected fills and leak proves a sensitive run's
	// page text clean before it reaches the model. Either nil fails closed.
	disclosure ProtectedDisclosure
	leak       protecteddata.Guard
	recorder   eventRecorder
	store      *storage.Store
	clock      shadway.Clock
	logger     *slog.Logger
	// judge answers the classification questions for steps that leave the fast
	// path; nil means none is configured and deterministic rules decide. policy
	// tunes the decision table.
	judge  shadway.Judge
	policy classify.Policy
	// sessionMinutes is the vendor's limit on one session; a run allowed
	// longer rolls over to a fresh session. Zero makes a run one session.
	sessionMinutes int
	// frames is the bucket replay frames go to; nil keeps none.
	frames objectstore.Store
}

// OpDriverDeps are the browser operation driver's collaborators.
type OpDriverDeps struct {
	Sessions   browser.Sessions
	Pages      browser.Pages
	Reasoner   *reasoner
	Proxy      ProxyAuthorizer
	Disclosure ProtectedDisclosure
	Leak       protecteddata.Guard
	Logger     *slog.Logger
	// Judge and Policy drive step classification (see Classify). A nil Judge
	// leaves classification to the deterministic rules.
	Judge  shadway.Judge
	Policy classify.Policy
	// SessionMinutes is the vendor plan's limit on one browser session. A
	// run allowed longer moves to a fresh session on the same page before
	// it. Zero caps nothing.
	SessionMinutes int
	// Frames is the replay frames bucket. Nil keeps no frames.
	Frames objectstore.Store
}

// NewOpDriver builds the browser operation driver from the binding and its deps.
func (b *Binding) NewOpDriver(d OpDriverDeps) *OpDriver {
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &OpDriver{
		sessions: d.Sessions, pages: d.Pages, reason: d.Reasoner, proxy: d.Proxy,
		disclosure: d.Disclosure, leak: d.Leak, recorder: storage.NewRecorder(b.store, b.clock),
		store: b.store, clock: b.clock, logger: logger, judge: d.Judge, policy: d.Policy,
		sessionMinutes: d.SessionMinutes, frames: d.Frames,
	}
}

var _ operation.LoopDriver = (*OpDriver)(nil)

func (o *OpDriver) Kind() string         { return browser.ActionRun }
func (o *OpDriver) Mode() operation.Mode { return operation.ModeLoop }

// Drive runs one leased browser operation to a resting or parked state. It reads
// the browser_runs row for bounds and session state, then dispatches on the
// operation's status: a queued operation starts a session, a running one is a
// takeover that reconciles its last effect before continuing.
func (o *OpDriver) Drive(ctx context.Context, h *operation.Handle) error {
	run, err := o.store.GetBrowserRun(ctx, h.Op().ExecutionKey)
	if err != nil {
		return err
	}
	o.releaseExpiredHolds(ctx)
	d := &opRun{
		o: o, ctx: ctx, h: h, execKey: h.Op().ExecutionKey, runID: run.ID, objective: run.Objective,
		identity: admission.Identity{OrgID: run.OrgID, Mode: run.Mode, OperationID: run.OperationID},
	}
	if o.pages != nil {
		// A fresh lease token per drive: attaching under it supersedes whatever
		// connection a previous lease holder left in its sidecar.
		d.lease = browser.Lease{Token: ids.New("bdl")}
		d.vision = o.reason.supportsVision(run.Model)
		defer d.detach()
	}
	switch h.Op().Status {
	case storage.OpQueued:
		return d.start(run)
	case storage.OpRunning:
		return d.resume(run)
	default:
		return fmt.Errorf("browserbind: operation %s in unexpected status %q", h.Op().ID, h.Op().Status)
	}
}

// opRun is one leased browser operation's driving state.
type opRun struct {
	o       *OpDriver
	ctx     context.Context
	h       *operation.Handle
	execKey string
	runID   string

	sessionID string
	replayRef string
	// startedAt is when the current vendor session opened (metering, the
	// hold window, rollover); clockFrom is when this drive's browsing began,
	// which the run's time limit counts from across rollovers.
	startedAt time.Time
	clockFrom time.Time
	proxyURL  string
	// sessionOpened is when the vendor session itself opened, for its time
	// limit (rollover, the hold window). It differs from startedAt when a run
	// takes over a session an earlier run held open: billing counts from the
	// takeover, the vendor's clock from the open.
	sessionOpened time.Time
	allowedFor    []string
	currentURL    string // the last observed page, checkpointed when the run waits for input
	// seen is the last observed page state, recorded on the step dispatched
	// from it so the next observation can tell whether that step changed
	// anything.
	seen pageState

	// Element-ref driving state (o.pages set).
	lease  browser.Lease
	vision bool
	// obs is the observation an act returned, consumed by the next turn so it
	// needs no second round trip.
	obs *browser.Observation
	// look asks the next observation for a screenshot.
	look bool
	// pageText is a read_text result, shown on the next turn only.
	pageText string
	// refusals counts consecutive turns refused before any claim because the
	// model's target did not match its ref; note tells the model why.
	refusals int
	note     string
	// slowTurns counts consecutive turns lost to a page too slow to describe
	// its target; the model was not at fault, but the run stops at the bound.
	slowTurns int
	// captured is the text this drive has saved, to spot a capture of the same
	// text again; repeats counts those in a row.
	captured map[string]string
	repeats  int
	// pending is an approved step to dispatch first after a resume; approved
	// is an approval carried to the model's repeat of a step.
	pending  *storage.OperationEffect
	approved *approvedTarget
	// sensitive latches once this drive disclosed a protected value; the
	// durable bit is set too, and a takeover reads it from the run row.
	sensitive bool

	// objective is the job's objective the on-task question is asked against;
	// identity attributes judge calls to the run's tenant; judgments caches
	// this drive's judgments by element fingerprint and URL template.
	objective string
	identity  admission.Identity
	judgments map[string]shadway.Judgment

	// step is the visit step the act in flight is recorded under; lastStep
	// is the one before it; title is the last observed page title.
	step     string
	lastStep string
	title    string
	// stepSeq is the visit step the last act landed on, which a frame is
	// filed under. frames counts this run's stored frames once loaded
	// (framesLoaded), and framedHash is the page the newest one shows, so an
	// act that left the page as it was stores no second picture of it.
	stepSeq      int
	frames       int
	framesLoaded bool
	framedHash   string
}

// start opens the vendor session for a queued operation. A cancel already
// requested, or a mandate no longer runnable, settles before any session opens.
func (d *opRun) start(run storage.BrowserRun) error {
	if done, err := d.checkStop(); done || err != nil {
		return err
	}
	minutes, err := effectiveBrowserMinutes(d.ctx, d.o.store, run.OrgID, run.Mode, run.MaxMinutes)
	if err != nil {
		return err
	}
	run.MaxMinutes = minutes
	if err := d.h.Transition(d.ctx, storage.OpRunning, "starting"); err != nil {
		return err
	}
	if started, err := d.takeHeld(run); started || err != nil {
		return err
	}

	spec := browser.StartSpec{
		SessionID:      newSessionUUID(),
		TimeoutMinutes: d.sessionTimeout(run.MaxMinutes),
		ViewportWidth:  run.ViewportWidth,
		ViewportHeight: run.ViewportHeight,
		Fullscreen:     d.o.pages != nil,
	}
	var revoke func()
	if len(run.AllowedDomains) > 0 && d.o.proxy == nil {
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be started with this job's domain restrictions. This is a Shadway problem, not the website.", nil)
	}
	if len(run.AllowedDomains) > 0 {
		proxyURL, rev, err := d.o.proxy.Authorize(run.ID, run.AllowedDomains)
		if err != nil {
			return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be started with this job's domain restrictions. This is a Shadway problem, not the website.", revoke)
		}
		spec.ProxyURL = proxyURL
		revoke = rev
	}
	d.allowedFor = run.AllowedDomains
	d.proxyURL = spec.ProxyURL

	state, err := d.o.sessions.Start(d.ctx, spec)
	if err != nil {
		if browser.IsStartUnknown(err) {
			// A billable session may exist whose id we never learned. Never
			// re-create it. It self-cleans at the vendor timeout.
			d.o.logger.Error("browserbind: start session", "run", d.runID, "error", err)
			return d.settle(storage.OpIndeterminate, browser.RunErrSessionStartUnknown, "Starting the browser timed out, so Shadway cannot tell whether it started. This is a Shadway problem, not the website.", revoke)
		}
		d.o.logger.Error("browserbind: start session", "run", d.runID, "error", err)
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be started. This is a Shadway problem, not the website.", revoke)
	}
	d.sessionID = state.ID
	d.replayRef = state.ReplayRef
	d.startedAt = d.o.clock.Now().UTC()
	d.sessionOpened = d.startedAt
	d.clockFrom = d.startedAt

	if d.o.pages != nil {
		// Record the session now, but keep the live view closed until the page
		// driver has attached: Steel stalls a new CDP connection while its
		// viewer stream is starting, once past the attach timeout.
		d.mirrorSession(run, state.CurrentURL, "starting")
		return d.startPages(run, revoke)
	}
	d.mirrorSession(run, state.CurrentURL, "running")
	return d.loop(run, revoke)
}

// resume reclaims a running operation whose previous holder's lease expired. It
// reconciles the last unresolved effect by observation before driving further,
// and settles if the session has since died.
func (d *opRun) resume(run storage.BrowserRun) error {
	minutes, err := effectiveBrowserMinutes(d.ctx, d.o.store, run.OrgID, run.Mode, run.MaxMinutes)
	if err != nil {
		return err
	}
	run.MaxMinutes = minutes
	if run.ProviderSessionID == "" {
		return d.settle(storage.OpIndeterminate, browser.RunErrSessionStartUnknown, "The browser from an earlier attempt was lost. This is a Shadway problem, not the website.", nil)
	}
	d.sessionID = run.ProviderSessionID
	d.replayRef = run.SessionReplayRef
	if run.StartedAt != nil {
		d.startedAt = *run.StartedAt
	} else {
		d.startedAt = run.CreatedAt
	}
	d.clockFrom = d.startedAt
	d.sessionOpened = d.startedAt
	d.allowedFor = run.AllowedDomains

	state, err := d.o.sessions.Get(d.ctx, d.sessionID)
	if err != nil || !state.Live {
		// The session is gone. If an act was mid-dispatch its outcome is unknown and
		// a fresh session cannot observe it: settle indeterminate. If the operation
		// had paused cleanly (waiting for input, every effect resolved) and has a
		// checkpoint, reopen a session and return to the paused page.
		if d.hasUnresolvedDispatch() {
			return d.settle(storage.OpIndeterminate, browser.RunErrSessionFailed, "The browser ended in the middle of a step, so Shadway cannot tell whether that step happened.", nil)
		}
		if d.h.Op().EffectsClaimed > 0 && run.CurrentURL != "" {
			return d.resumeFromCheckpoint(run)
		}
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser ended before it could do anything. This is a Shadway problem, not the website.", nil)
	}
	if d.o.pages != nil {
		return d.resumePages(run)
	}
	if err := d.reconcileLast(state); err != nil {
		return err
	}
	return d.loop(run, nil)
}

// hasUnresolvedDispatch reports whether the operation left an effect mid-dispatch,
// whose outcome only the original session could have observed. It is the safety gate
// on reopening: a clean input-wait resolved every effect before parking, so nothing
// is outstanding; a crash mid-act leaves a dispatching effect that a fresh session
// must not reopen past.
func (d *opRun) hasUnresolvedDispatch() bool {
	effs, err := d.o.store.ListUnresolvedOperationEffects(d.ctx, d.h.Op().ID)
	if err != nil {
		return true // fail safe: treat an unknown effect state as outstanding
	}
	for _, eff := range effs {
		if eff.Status == storage.EffectDispatching || eff.Status == storage.EffectIndeterminate {
			return true
		}
	}
	return false
}

// resumeFromCheckpoint opens a fresh session and returns to the page the operation
// paused on, then drives on. A session that will not open, or a page that will not
// load (an expired login, a gated URL), settles the run resume_unavailable rather
// than pretending the wait can continue. The reasoner re-observes the restored page
// and decides from there.
func (d *opRun) resumeFromCheckpoint(run storage.BrowserRun) error {
	spec := browser.StartSpec{
		SessionID:      newSessionUUID(),
		TimeoutMinutes: d.sessionTimeout(run.MaxMinutes),
		ViewportWidth:  run.ViewportWidth,
		ViewportHeight: run.ViewportHeight,
		Fullscreen:     d.o.pages != nil,
	}
	var revoke func()
	if len(run.AllowedDomains) > 0 && d.o.proxy == nil {
		return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be started with this job's domain restrictions. This is a Shadway problem, not the website.", nil)
	}
	if len(run.AllowedDomains) > 0 {
		proxyURL, rev, err := d.o.proxy.Authorize(run.ID, run.AllowedDomains)
		if err != nil {
			return d.settle(storage.OpFailed, browser.RunErrResumeUnavailable, "The browser could not be reopened with this job's domain restrictions. This is a Shadway problem, not the website.", nil)
		}
		spec.ProxyURL = proxyURL
		revoke = rev
	}
	d.allowedFor = run.AllowedDomains
	d.proxyURL = spec.ProxyURL

	state, err := d.o.sessions.Start(d.ctx, spec)
	if err != nil {
		return d.settle(storage.OpFailed, browser.RunErrResumeUnavailable, "The browser could not be reopened to continue. This is a Shadway problem, not the website.", revoke)
	}
	// The replaced session's time is billable up to now; if it was already
	// metered when the run parked, this is a no-op.
	d.meterSession()
	d.sessionID = state.ID
	d.replayRef = state.ReplayRef
	d.startedAt = d.o.clock.Now().UTC()
	d.sessionOpened = d.startedAt
	d.clockFrom = d.startedAt

	if d.o.pages != nil {
		if err := d.attachAndGo(run.CurrentURL); err != nil {
			return d.settle(storage.OpFailed, browser.RunErrResumeUnavailable, "The browser could not return to the page it paused on; the page may have expired.", revoke)
		}
		if err := d.pickUpApproval(); err != nil {
			return err
		}
		d.resumeStep(run.ID)
		d.mirrorSession(run, run.CurrentURL, "running")
		return d.loopPages(run, revoke)
	}
	for _, act := range expandAct(browser.Act{Kind: actNavigate, Text: run.CurrentURL}) {
		if err := d.o.sessions.Act(d.ctx, d.sessionID, act); err != nil {
			return d.settle(storage.OpFailed, browser.RunErrResumeUnavailable, "The browser could not return to the page it paused on; the page may have expired.", revoke)
		}
	}
	d.mirrorSession(run, run.CurrentURL, "running")
	return d.loop(run, revoke)
}

// reconcileLast settles the operation's newest unresolved effect by observation.
// It never re-dispatches: an interrupted act may have landed, so the honest
// outcome is a verdict from the fresh page, defaulting to unknown.
func (d *opRun) reconcileLast(state browser.SessionState) error {
	effs, err := d.o.store.ListUnresolvedOperationEffects(d.ctx, d.h.Op().ID)
	if err != nil {
		return err
	}
	if len(effs) == 0 {
		return nil
	}
	eff := effs[0] // newest first
	if eff.Status == storage.EffectAuthorized {
		// Approved while the run was parked, never dispatched. A coordinate
		// step is not replayed against a page that may have moved.
		if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
			return err
		}
		return d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "approved after the session ended; not replayed")
	}
	verdict := d.o.reason.Reconcile(d.ctx, reconcileInput{
		operationID: d.h.Op().ID,
		step:        storage.BrowserRunStep{URLBefore: effectURLBefore(eff)},
		currentURL:  state.CurrentURL,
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

// loop is the observe, reason, claim, act, settle cycle. It re-checks the live
// mandate and refreshes authority before every step, enforces the claim-count
// and wall-clock bounds, and turns the reasoner's decision into one fenced effect.
func (d *opRun) loop(run storage.BrowserRun, revoke func()) error {
	for {
		auth, stop, err := d.preStep(run, revoke)
		if stop {
			return err
		}
		steps := d.h.Op().EffectsClaimed

		state, shot, page, err := d.observe(run)
		if err != nil {
			d.o.logger.Error("browserbind: observe", "run", d.runID, "session", d.sessionID, "error", err)
			return d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser stopped responding. This is a Shadway problem, not the website.", revoke)
		}
		d.currentURL = state.CurrentURL
		if !hostAllowed(state.CurrentURL, d.allowedFor) {
			return d.settle(storage.OpFailed, browser.RunErrDomainBlocked, "The browser reached a site outside the domains this job may visit, so it stopped.", revoke)
		}

		// Measure what the last steps did, then let the governor decide whether
		// this run is still making progress before the model is asked anything.
		d.seen = pageState{url: sanitizeURL(state.CurrentURL), frame: fingerprint(shot.PNG)}
		if page.Read {
			scroll := page.ScrollY
			d.seen.scroll = &scroll
		}
		history, err := d.history(d.seen)
		if err != nil {
			d.release(revoke)
			return err
		}
		progress := govern(history, state.CurrentURL)
		if progress.stop {
			return d.settle(storage.OpFailed, progress.code, progress.reason, revoke)
		}

		// The operation path has no sensitive-mode observation yet: it fetches a raw
		// frame, while the legacy driver proves a sensitive run's DOM text clean
		// before it takes pixels at all (see driver.observeSensitive). Until that
		// machinery is ported here, a sensitive run withholds its frame rather than
		// hand the model one nothing has cleared. Failing closed costs the model a
		// screenshot; failing open would put a disclosed value in a vendor request.
		obs := observation{screenshot: shot, title: page.Title, text: page.Text}
		if run.Sensitive {
			obs = observation{withheld: true}
		}
		decision, err := d.o.reason.Decide(d.ctx, decideInput{
			run: d.reasonerView(run, steps), authority: toTaskAuthority(auth), obs: obs, currentURL: state.CurrentURL,
			history: history, warning: joinNotes(progress.warning, d.note),
		})
		if err != nil {
			d.modelFailed(run, err)
			return d.settle(storage.OpFailed, browser.RunErrModelError, "The browsing model did not respond. This is a Shadway problem, not the website.", revoke)
		}

		d.note = ""
		if decision.kind != decisionProtocol {
			d.refusals = 0
		}
		settled, err := d.applyDecision(run, auth, decision, state.CurrentURL, revoke)
		if err != nil || settled {
			return err
		}
	}
}

// preStep runs the checks every turn starts with: cancel, the live mandate,
// the step budget, and the wall clock. stop is true when the operation settled
// or the drive must end; err is what the loop returns then.
func (d *opRun) preStep(run storage.BrowserRun, revoke func()) (auth operation.Authority, stop bool, err error) {
	if d.ctx.Err() != nil {
		return auth, true, d.ctx.Err()
	}
	if err := d.h.Reload(d.ctx); err != nil {
		d.release(revoke)
		return auth, true, err
	}
	if done, err := d.checkStop(); err != nil {
		d.release(revoke)
		return auth, true, err
	} else if done {
		d.release(revoke)
		return auth, true, nil
	}
	auth, err = d.h.Authority(d.ctx)
	if err != nil {
		d.release(revoke)
		return auth, true, err
	}
	if !auth.Runnable {
		code := browser.RunErrCanceled
		if auth.Revoked {
			code = browser.RunErrMandateRevoked
		}
		return auth, true, d.settle(storage.OpCanceled, code, "mandate no longer authorizes this run", revoke)
	}
	if steps := d.h.Op().EffectsClaimed; steps >= run.MaxSteps {
		history, err := d.history(pageState{})
		if err != nil {
			d.release(revoke)
			return auth, true, err
		}
		return auth, true, d.settle(storage.OpFailed, browser.RunErrMaxSteps, budgetReason(history, run.MaxSteps, d.currentURL), revoke)
	}
	minutes, err := effectiveBrowserMinutes(d.ctx, d.o.store, run.OrgID, run.Mode, run.MaxMinutes)
	if err != nil {
		d.release(revoke)
		return auth, true, err
	}
	if d.o.clock.Now().UTC().After(d.clockFrom.Add(time.Duration(minutes) * time.Minute)) {
		return auth, true, d.settle(storage.OpFailed, browser.RunErrMaxMinutes, "The job ran out of time for browsing.", revoke)
	}
	if d.dueForRollover(minutes) {
		if stop, err := d.rollover(run, revoke); stop {
			return auth, true, err
		}
	}
	return auth, false, nil
}

// applyDecision turns one reasoner decision into a settle, a park, or one claimed
// effect. It returns settled true when the operation reached a resting or parked
// state and the loop should stop.
func (d *opRun) applyDecision(run storage.BrowserRun, auth operation.Authority, dec decision, currentURL string, revoke func()) (bool, error) {
	switch dec.kind {
	case decisionDone:
		return true, d.settle(storage.OpCompleted, "", dec.summary, revoke)
	case decisionFail:
		return true, d.settle(storage.OpFailed, browser.RunErrAgentFailed, dec.summary, revoke)
	case decisionRequestInput:
		return true, d.awaitInput(run, dec.summary, revoke)
	case decisionProtocol:
		return d.slip(run, dec, revoke)
	case decisionAct:
		return d.executeStep(run, auth, dec, currentURL, revoke)
	default:
		return true, d.settle(storage.OpFailed, browser.RunErrModelProtocol, "The browsing model gave an answer Shadway could not act on.", revoke)
	}
}

// executeStep claims one effect (consuming the step budget under the fence),
// dispatches the act, and settles the effect by its outcome. It never
// re-dispatches: an indeterminate act is left for the next takeover to reconcile.
//
// The commit barrier runs here, before any dispatch. Every act is classified by its
// semantic consequence, independently of the reasoner. A free class (reading,
// navigating, preparing a form) dispatches directly; a consequential class is gated
// through the deterministic effect guard, which authorizes, denies, or requires a
// human decision. A denied or approval-requiring act does not dispatch: the run
// settles with the reason, so a consequential act never reaches the page unless the
// mandate authorized it outright.
func (d *opRun) executeStep(run storage.BrowserRun, auth operation.Authority, dec decision, currentURL string, revoke func()) (bool, error) {
	ev := d.evidence(dec, currentURL)
	v := d.classifyStep(ev)
	eff, outcome, err := d.claimStep(v, string(dec.act.Kind), stepParams(dec, currentURL, d.seen, v), pixelGate(run, revoke, ev, v))
	switch {
	case err != nil || outcome == claimEnded:
		return true, err
	case outcome == claimDeclined:
		// A coordinate step has no element to steer the model away from; end
		// the run with the person's answer rather than guess around it.
		return true, d.settle(storage.OpFailed, browser.RunErrActionUnauthorized, "The person declined: "+pixelGate(run, revoke, ev, v).question, revoke)
	}
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return false, err
	}

	for _, act := range expandAct(dec.act) {
		if err := d.o.sessions.Act(d.ctx, d.sessionID, act); err != nil {
			if browser.IsIndeterminate(err) {
				return false, d.h.SettleEffect(d.ctx, storage.EffectSettle{
					EffectIndex: eff.EffectIndex, Status: storage.EffectIndeterminate, Error: "act outcome unknown",
				})
			}
			return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, truncate(err.Error(), 240))
		}
	}
	if err := d.settleStep(eff.EffectIndex, storage.ResolutionApplied, ""); err != nil {
		return false, err
	}
	d.mirrorSession(run, currentURL, "running")
	return false, nil
}

// deferStep parks the operation until a platform admission window clears, without
// consuming step or effect budget: the runner re-leases and re-drives it at retryAt,
// re-deriving the next act, so a deferred effect is retried rather than dropped or
// counted. It ends this drive; the operation stays running with a future lease.
func (d *opRun) deferStep(retryAt time.Time) error {
	return d.h.DeferReDrive(d.ctx, retryAt)
}

// claimAuthorized claims a pre-authorized effect: a free class, a deployment
// with no guard, or an act already covered by an earlier approval.
func (d *opRun) claimAuthorized(kind string, params []byte) (storage.OperationEffect, bool, error) {
	eff, ok, deferUntil, err := d.h.ClaimEffect(d.ctx, operation.EffectProposal{
		Kind: kind, Params: params, Authorized: true,
	})
	if err != nil {
		return storage.OperationEffect{}, false, err
	}
	if !deferUntil.IsZero() {
		return storage.OperationEffect{}, true, d.deferStep(deferUntil)
	}
	if !ok {
		return storage.OperationEffect{}, true, d.settle(storage.OpFailed, browser.RunErrAgentFailed, "The job has used all the browser steps it is allowed.", nil)
	}
	return eff, false, nil
}

// evidence builds the classifier's view of an act. It inspects the target control
// when the session backend supports it (Steel does, over CDP); when inspection is
// unsupported or fails, the element is left unavailable and the classifier falls
// back to the act kind, the URL, and any typed text, treating an ambiguous act as
// consequential.
func (d *opRun) evidence(dec decision, currentURL string) ActEvidence {
	ev := ActEvidence{
		Kind: normalizeAct(dec.act.Kind), Text: dec.act.Text, URL: currentURL, Subgoal: dec.summary,
	}
	if insp, ok := d.o.sessions.(browser.Inspector); ok && actHasPoint(dec.act.Kind) {
		if el, err := insp.Inspect(d.ctx, d.sessionID, dec.act.X, dec.act.Y); err == nil {
			ev.Element = el
		}
	}
	return ev
}

// normalizeAct maps the reasoner's act vocabulary onto the classifier's.
func normalizeAct(k browser.ActKind) string {
	switch k {
	case browser.ActClick, browser.ActDoubleClick:
		return ActClick
	case browser.ActType:
		return ActType
	case browser.ActKey:
		return ActKey
	case browser.ActScroll:
		return ActScroll
	case browser.ActMove:
		return ActMove
	case browser.ActWait:
		return ActWait
	case actNavigate:
		return ActNavigate
	default:
		return string(k)
	}
}

// actHasPoint reports whether an act targets a screen coordinate worth inspecting.
func actHasPoint(k browser.ActKind) bool {
	return k == browser.ActClick || k == browser.ActDoubleClick
}

// settleStep resolves a dispatched effect: executed first (the dispatch
// completed), then resolved with its world-effect verdict.
func (d *opRun) settleStep(effectIndex int, resolution, errStr string) error {
	if err := d.h.SettleEffect(d.ctx, storage.EffectSettle{
		EffectIndex: effectIndex, Status: storage.EffectExecuted, MarkExecuted: true, Error: errStr,
	}); err != nil {
		return err
	}
	return d.h.SettleEffect(d.ctx, storage.EffectSettle{
		EffectIndex: effectIndex, Status: storage.EffectResolved, Resolution: resolution,
	})
}

// observe captures the current frame, the page's address, and, on a run that
// is not sensitive, the page's title and visible text.
//
// The address must never silently go blank: the reasoner is told where it is,
// and the progress check compares addresses. The vendor's session view is
// best-effort, so a missing address falls back to the page read, then to the
// last known address, and each fallback is logged.
func (d *opRun) observe(run storage.BrowserRun) (browser.SessionState, browser.Screenshot, browser.Page, error) {
	state, err := d.o.sessions.Get(d.ctx, d.sessionID)
	if err != nil {
		return browser.SessionState{}, browser.Screenshot{}, browser.Page{}, err
	}
	if !state.Live {
		return browser.SessionState{}, browser.Screenshot{}, browser.Page{}, errors.New("session not live")
	}
	shot, err := d.o.sessions.Screenshot(d.ctx, d.sessionID)
	if err != nil {
		return browser.SessionState{}, browser.Screenshot{}, browser.Page{}, err
	}
	// A sensitive run's page may show a protected value, so its text is never
	// read, even though it would not reach the model.
	var page browser.Page
	if reader, ok := d.o.sessions.(browser.PageReader); ok && !run.Sensitive {
		if page, err = reader.ReadPage(d.ctx, d.sessionID); err != nil {
			d.o.logger.Warn("browserbind: page read failed", "run", d.runID, "error", err)
		}
	}
	switch {
	case state.CurrentURL != "":
	case page.URL != "":
		state.CurrentURL = page.URL
	case d.currentURL != "":
		d.o.logger.Warn("browserbind: page address unavailable; using the last known one", "run", d.runID)
		state.CurrentURL = d.currentURL
	default:
		d.o.logger.Warn("browserbind: page address unavailable", "run", d.runID)
	}
	return state, shot, page, nil
}

// history rebuilds the run's recent steps from its effects, measuring each
// against the page state now. It reads the durable effects rather than any
// in-memory record, so a runner that took the operation over sees the same
// history as the one that started it.
func (d *opRun) history(now pageState) ([]stepRecord, error) {
	effects, err := d.o.store.ListRecentOperationEffects(d.ctx, d.h.Op().ID, historySteps+stopAfterUnchanged)
	if err != nil {
		return nil, err
	}
	return stepHistory(effects, now), nil
}

// park moves the operation to waiting_input and wakes the parent, releasing the
// session. A resume path for waiting_input arrives with the needs machinery; for
// now the parent places a new run to continue.
// awaitInput parks the operation on an input need and releases the session. The run
// keeps its checkpoint (the current page is mirrored) but holds no vendor session
// while it waits, so a wait of any length costs nothing. The parent answers the
// need, the runner re-leases the now-running operation, and resume opens a fresh
// session and returns to the checkpointed page. Input needs are structured (the
// parent sees the prompt), unlike the opaque park they replace.
func (d *opRun) awaitInput(run storage.BrowserRun, prompt string, revoke func()) error {
	d.release(revoke)
	d.meterSession()
	d.endSteps(run.ID, storage.VisitStepWaiting)
	if _, err := d.h.RequestInput(d.ctx, operation.NeedRequest{Question: truncate(prompt, 2000)}); err != nil {
		return err
	}
	// Checkpoint the page the run paused on so resume can return to it. mirrorFinal
	// records the parked status but does not carry a URL, so write the checkpoint
	// first while the current URL is still known.
	if err := d.o.store.MirrorBrowserRunSession(d.ctx, d.execKey, storage.BrowserRunUpdate{
		Status: "waiting_input", CurrentURL: sanitizeURL(d.currentURL),
	}, d.h.Op().EffectsClaimed); err != nil {
		d.o.logger.Warn("browserbind: checkpoint on input wait", "run", d.runID, "error", err)
	}
	return nil
}

// settle drives the operation to a terminal status, releases the session and
// proxy credential, records provider cost, and wakes the parent. The wake is
// routed by the runner's delivery sweep, not here.
func (d *opRun) settle(status, code, summary string, revoke func()) error {
	if status != storage.OpCompleted || !d.holdSession(revoke) {
		d.release(revoke)
	}
	stepState := storage.VisitStepFailed
	if status == storage.OpCompleted {
		stepState = storage.VisitStepDone
	}
	d.endSteps(d.runID, stepState)
	var seconds int
	if !d.startedAt.IsZero() {
		seconds = int(d.o.clock.Now().UTC().Sub(d.startedAt).Seconds())
	}
	d.meterSession()
	// A completed run carries the captures that prove what it did, graded by
	// its steps (see runEvidence), so the job may cite them to settle the
	// steps the run covered. A run that failed or stopped shows nothing done.
	var (
		evidence []string
		observed bool
	)
	result := resultText(summary)
	if status == storage.OpCompleted {
		evidence, observed = d.runEvidence()
		result = d.completedResult(summary)
	}
	if err := d.h.SettleWithEvidence(d.ctx, status, code, result, outcomeJSON(result, observed), evidence); err != nil {
		return err
	}
	d.recordCost(seconds)
	run, err := d.o.store.GetBrowserRun(d.ctx, d.execKey)
	if err == nil {
		d.mirrorFinal(run, status, code, result, seconds)
	}
	return nil
}

// checkStop reports whether a durable cancel request has settled the operation.
func (d *opRun) checkStop() (bool, error) {
	if d.h.Op().CancelRequestedAt == nil {
		return false, nil
	}
	return true, d.settle(storage.OpCanceled, browser.RunErrCanceled, "canceled by request", nil)
}

// reasonerView projects the browser_runs bounds row plus the operation's live
// step count into the storage.BrowserRun the reasoner reads. The reasoner is
// unchanged; it only ever reads a handful of these fields.
func (d *opRun) reasonerView(run storage.BrowserRun, stepsTaken int) storage.BrowserRun {
	run.StepsTaken = stepsTaken
	return run
}

// mirrorSession projects live session state onto the browser_runs view.
func (d *opRun) mirrorSession(run storage.BrowserRun, currentURL, status string) {
	if err := d.o.store.MirrorBrowserRunSession(d.ctx, d.execKey, storage.BrowserRunUpdate{
		Status: status, CurrentURL: sanitizeURL(currentURL), ProviderSessionID: d.sessionID,
		SessionReplayRef: d.replayRef, StartedAt: ptrTime(d.startedAt),
		PageTitle: truncate(d.title, 200), Masked: d.o.pages != nil,
	}, d.h.Op().EffectsClaimed); err != nil {
		d.o.logger.Warn("browserbind: mirror session", "run", d.runID, "error", err)
	}
}

// mirrorFinal projects the terminal or parked state onto the browser_runs view.
func (d *opRun) mirrorFinal(run storage.BrowserRun, status, code, summary string, seconds int) {
	if err := d.o.store.MirrorBrowserRunSession(d.ctx, d.execKey, storage.BrowserRunUpdate{
		Status: status, ErrorCode: code, ResultSummary: summary, SessionReplayRef: d.replayRef,
		SessionSeconds: seconds, FinishedAt: ptrTime(d.o.clock.Now().UTC()),
	}, d.h.Op().EffectsClaimed); err != nil {
		d.o.logger.Warn("browserbind: mirror final", "run", d.runID, "error", err)
	}
}

// recordCost writes one provider-cost row for the operation's session time, keyed
// off the execution key so a replay never double-counts.
func (d *opRun) recordCost(seconds int) {
	if seconds <= 0 {
		return
	}
	if err := d.o.store.RecordProviderCost(d.ctx, storage.ProviderCost{
		OperationID: d.execKey + ":cost", OrgID: d.h.Op().OrgID, Mode: d.h.Op().Mode,
		Provider: "browser", Kind: "browser_session_seconds",
		Unknown: true, Currency: "USD", // Duration is not a provider dollar amount.
		OccurredAt: d.o.clock.Now().UTC(),
	}); err != nil {
		d.o.logger.Warn("browserbind: record provider cost", "run", d.runID, "error", err)
	}
}

// meterSession records the active browser time of the session segment that
// started at startedAt and ends now. A run that waits for input releases its
// session, so one run can bill several segments; each is identified by when
// it opened, which makes re-metering the same segment a no-op.
func (d *opRun) meterSession() {
	if d.startedAt.IsZero() {
		return
	}
	op := d.h.Op()
	recordBrowserTime(d.ctx, d.o.store, d.o.logger, browserSegment{
		key: d.execKey, orgID: op.OrgID, mode: op.Mode, mandateID: op.MandateID, runID: d.runID,
		start: d.startedAt, end: d.o.clock.Now().UTC(),
	})
}

// release best-effort tears down the vendor session and revokes the proxy
// credential. Failures are logged, never fatal: the session self-cleans at its
// vendor timeout.
func (d *opRun) release(revoke func()) {
	if revoke != nil {
		revoke()
	}
	if d.sessionID == "" {
		return
	}
	d.detach()
	if err := d.o.sessions.Release(context.WithoutCancel(d.ctx), d.sessionID); err != nil {
		d.o.logger.Warn("browserbind: release session", "run", d.runID, "error", err)
	}
	d.sessionID = ""
}

// toTaskAuthority adapts the operation runtime's authority projection to the
// browser reasoner's TaskAuthority, which carries the same fields.
func toTaskAuthority(a operation.Authority) TaskAuthority {
	return TaskAuthority{
		Runnable: a.Runnable, Revoked: a.Revoked, Version: a.Version,
		Prohibitions: a.Prohibitions, MaxSpendMinor: a.MaxSpendMinor,
		MandateID: a.MandateID, Principal: a.Principal,
	}
}

// stepParams is the redacted, secret-free record of one claimed effect: the
// action kind and the sanitized page it acted from, so a takeover reconcile can
// compare the current page against where the act started.
// stepParams is the step's durable record: what was done, where, why the model
// chose it, and the page it was done on. The step history the reasoner sees is
// rebuilt from these, so it survives a takeover. url_before is also read by
// takeover reconciliation.
func stepParams(dec decision, currentURL string, before pageState, v stepVerdict) []byte {
	b, _ := json.Marshal(newStepRecord(dec, currentURL, before).withVerdict(v))
	return b
}

// effectURLBefore reads the sanitized before-URL recorded on an effect.
func effectURLBefore(eff storage.OperationEffect) string {
	var p struct {
		URLBefore string `json:"url_before"`
	}
	_ = json.Unmarshal(eff.Params, &p)
	return p.URLBefore
}

// outcomeJSON is the operation's terminal outcome blob the parent snapshot
// renders. result is already bounded by settle.
func outcomeJSON(result string, observed bool) []byte {
	out := map[string]any{"summary": result}
	if observed {
		out[operation.OutcomeObserved] = true
	}
	b, _ := json.Marshal(out)
	return b
}
