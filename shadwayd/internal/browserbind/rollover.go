package browserbind

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// A vendor session lives at most sessionMinutes (the vendor plan's limit), but
// a run may need longer. Before the session's time runs out, the run opens a
// fresh one seeded with the old one's cookies, returns to the same page, and
// lets the old one go. People watching see the view switch to the new session
// through the run's stream; the run itself never notices.

// rolloverMargin is how long before the vendor's limit the run moves on: room
// for one slow step plus the switch, so the old session never dies mid-act.
const rolloverMargin = 2 * time.Minute

// sessionTimeout is the vendor timeout for one session of a run allowed
// runMinutes in all.
func (d *opRun) sessionTimeout(runMinutes int) int {
	if d.o.sessionMinutes > 0 && (runMinutes <= 0 || runMinutes > d.o.sessionMinutes) {
		return d.o.sessionMinutes
	}
	return runMinutes
}

// dueForRollover reports whether the current session is close to its vendor
// limit while the run still has time left to use another.
func (d *opRun) dueForRollover(runMinutes int) bool {
	if d.o.pages == nil || d.sessionID == "" || d.sessionOpened.IsZero() {
		return false
	}
	limit := d.sessionTimeout(runMinutes)
	if limit >= runMinutes {
		return false
	}
	now := d.o.clock.Now().UTC()
	sessionEnds := d.sessionOpened.Add(time.Duration(limit) * time.Minute)
	runEnds := d.clockFrom.Add(time.Duration(runMinutes) * time.Minute)
	return now.After(sessionEnds.Add(-rolloverMargin)) && runEnds.After(sessionEnds)
}

// rollover moves the run to a fresh session on the same page. A replacement
// that will not open leaves the run on its current session, which still has
// the margin to finish a step; a replacement that opens but cannot reach the
// page settles the run, since the old session is about to end. stop is true
// when the run settled.
func (d *opRun) rollover(run storage.BrowserRun, revoke func()) (stop bool, err error) {
	var seed []byte
	if exp, ok := d.o.sessions.(browser.ContextExporter); ok {
		blob, err := exp.ExportContext(d.ctx, d.sessionID)
		if err != nil {
			// Without cookies the new session may be signed out; the model
			// sees the sign-in page and handles it like any other.
			d.o.logger.Warn("browserbind: export session context for rollover", "run", d.runID, "error", err)
		}
		seed = blob
	}
	state, err := d.o.sessions.Start(d.ctx, browser.StartSpec{
		SessionID:      newSessionUUID(),
		TimeoutMinutes: d.sessionTimeout(run.MaxMinutes),
		ViewportWidth:  run.ViewportWidth,
		ViewportHeight: run.ViewportHeight,
		Fullscreen:     true,
		ProxyURL:       d.proxyURL,
		Context:        seed,
	})
	if err != nil {
		d.o.logger.Warn("browserbind: open rollover session", "run", d.runID, "error", err)
		return false, nil
	}

	old := d.sessionID
	d.detach()
	d.meterSession()
	d.sessionID = state.ID
	d.replayRef = state.ReplayRef
	d.startedAt = d.o.clock.Now().UTC()
	d.sessionOpened = d.startedAt
	if err := d.o.sessions.Release(context.WithoutCancel(d.ctx), old); err != nil {
		d.o.logger.Warn("browserbind: release session after rollover", "run", d.runID, "error", err)
	}
	page := d.pageNow(run)
	if err := d.attachAndGo(page); err != nil {
		return true, d.settle(storage.OpFailed, browser.RunErrResumeUnavailable, "The browser could not move to a fresh session on the same page. This is a Shadway problem, not the website.", revoke)
	}
	d.mirrorSession(run, page, "running")
	return false, nil
}

// pageNow is the address the run is on. Early in a drive the loop has not
// recorded one yet, so it falls back to the last observation, the run's
// checkpoint, then its start page: a fresh session must never be left blank.
func (d *opRun) pageNow(run storage.BrowserRun) string {
	switch {
	case d.currentURL != "":
		return d.currentURL
	case d.obs != nil && d.obs.URL != "":
		return d.obs.URL
	case run.CurrentURL != "":
		return run.CurrentURL
	default:
		return run.StartURL
	}
}
