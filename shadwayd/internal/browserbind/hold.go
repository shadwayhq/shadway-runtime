package browserbind

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// A job's browser steps used to start from nothing: each new run opened a
// fresh browser, navigated back to the page the last one had just left, and
// lost its sign-ins and scroll position. A run that finishes now keeps its
// browser open for a short while, and the job's next browser step takes it
// over and carries on from the same page.
//
// Only a plain session is held. One routed through a run's own egress proxy
// carries that run's proxy credential, and one that handled a protected value
// may show it, which a new run's model must never read; both are released as
// before. A hold nobody takes is released when it passes, and the vendor's
// session timeout releases it regardless.

const (
	// holdFor is how long a finished run's browser waits for the next step.
	holdFor = 5 * time.Minute
	// holdMinLeft is the session time a hold needs to be worth keeping.
	holdMinLeft = 3 * time.Minute
	// expiredHoldBatch bounds how many expired holds one drive releases.
	expiredHoldBatch = 10
	// holdReleaseSlack runs a hold's release just after it has passed, so the
	// expiry comparison in the database sees it as expired.
	holdReleaseSlack = 5 * time.Second
)

// holdSession keeps the session open for the job's next browser step instead
// of releasing it, and reports whether it did. On false the caller releases.
func (d *opRun) holdSession(revoke func()) bool {
	if d.o.pages == nil || d.sessionID == "" || revoke != nil || d.sensitive || d.sessionOpened.IsZero() {
		return false
	}
	run, err := d.o.store.GetBrowserRun(d.ctx, d.execKey)
	if err != nil || run.Sensitive || len(run.AllowedDomains) > 0 || run.TaskID == "" {
		return false
	}
	now := d.o.clock.Now().UTC()
	ends := d.sessionOpened.Add(time.Duration(d.sessionTimeout(run.MaxMinutes)) * time.Minute)
	until := now.Add(holdFor)
	if last := ends.Add(-time.Minute); last.Before(until) {
		until = last
	}
	if until.Sub(now) < holdMinLeft-time.Minute {
		return false
	}
	d.detach()
	if err := d.o.store.HoldBrowserSession(d.ctx, d.execKey, until); err != nil {
		d.o.logger.Warn("browserbind: hold session", "run", d.runID, "error", err)
		return false
	}
	// The session stays on the row (the next run takes it from there); this
	// drive no longer owns it.
	d.sessionID = ""
	// Release it when the hold passes rather than waiting for the next drive,
	// which may be hours away while the vendor bills the open session. The
	// release claims expired rows atomically, so it is safe alongside the
	// sweep at the start of a drive and in other processes.
	time.AfterFunc(until.Sub(now)+holdReleaseSlack, func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(d.ctx), time.Minute)
		defer cancel()
		d.o.releaseExpiredHolds(ctx)
	})
	return true
}

// takeHeld starts a run on a session an earlier run in the same task held
// open, and drives it on. started is false when there was none to take, or
// it had already closed; the caller then opens a fresh session.
func (d *opRun) takeHeld(run storage.BrowserRun) (started bool, err error) {
	if d.o.pages == nil || len(run.AllowedDomains) > 0 || run.TaskID == "" {
		return false, nil
	}
	now := d.o.clock.Now().UTC()
	held, err := d.o.store.TakeHeldBrowserSession(d.ctx, run.TaskID, d.execKey, now)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		d.o.logger.Warn("browserbind: take held session", "run", d.runID, "error", err)
		return false, nil
	}
	state, err := d.o.sessions.Get(d.ctx, held.SessionID)
	if err != nil || !state.Live {
		_ = d.o.sessions.Release(context.WithoutCancel(d.ctx), held.SessionID)
		return false, nil
	}
	d.sessionID = held.SessionID
	d.startedAt, d.clockFrom = now, now
	d.sessionOpened = now
	if held.StartedAt != nil {
		d.sessionOpened = *held.StartedAt
	}
	d.mirrorSession(run, held.CurrentURL, "starting")
	// Stay on the page the last step left unless this step names another.
	target := ""
	if run.StartURL != "" && !sameAddress(run.StartURL, held.CurrentURL) {
		target = run.StartURL
	}
	if err := d.attachAndGo(target); err != nil {
		d.o.logger.Error("browserbind: attach to a held session", "run", d.runID, "session", d.sessionID, "error", err)
		return true, d.settle(storage.OpFailed, browser.RunErrSessionFailed, "The browser could not be reconnected. This is a Shadway problem, not the website.", nil)
	}
	page := held.CurrentURL
	if d.obs != nil {
		page = d.obs.URL
	}
	d.mirrorSession(run, page, "running")
	return true, d.loopPages(run, nil)
}

// releaseExpiredHolds lets go of held sessions nobody took. It runs when a
// hold passes and at the start of every drive; best effort, since the
// vendor's timeout is the backstop.
func (o *OpDriver) releaseExpiredHolds(ctx context.Context) {
	if o.pages == nil {
		return
	}
	sessions, err := o.store.ExpiredBrowserHolds(ctx, o.clock.Now().UTC(), expiredHoldBatch)
	if err != nil {
		o.logger.Warn("browserbind: read expired holds", "error", err)
		return
	}
	for _, id := range sessions {
		if err := o.sessions.Release(context.WithoutCancel(ctx), id); err != nil {
			o.logger.Warn("browserbind: release expired hold", "session", id, "error", err)
		}
	}
}

// sameAddress reports whether two addresses name the same page, ignoring the
// fragment and a trailing slash.
func sameAddress(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return a == b
	}
	norm := func(u *url.URL) string {
		u.Fragment = ""
		if u.Path == "/" {
			u.Path = ""
		}
		return u.String()
	}
	return norm(ua) == norm(ub)
}
