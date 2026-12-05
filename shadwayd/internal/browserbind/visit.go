package browserbind

import (
	"net/url"
	"strings"
	"unicode"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// The visit record is what people watching a run see: steps in plain words,
// grouped from the model's own description of each act. It is a projection
// for people, written best effort. The operation's effect ledger stays the
// record the runtime trusts, so a failed write here is logged, never fatal.

// maxStepText bounds a step line; longer model text is cut at a word.
const maxStepText = 120

// noteStep picks the words the act about to happen is recorded under: the
// model's, else the step before it, else where the browser is.
func (d *opRun) noteStep(p pageDecision, obs browser.Observation) {
	text := cleanStepText(p.step)
	if text == "" {
		text = d.lastStep
	}
	if text == "" {
		text = workingOn(obs.URL)
	}
	d.step = text
}

// recordStep counts an act that reached the page under its step.
func (d *opRun) recordStep(run storage.BrowserRun, pageURL string) {
	if d.step == "" {
		return
	}
	step, err := d.o.store.AppendBrowserVisitAct(d.ctx, run, d.step, sanitizeURL(pageURL))
	if err != nil {
		d.o.logger.Warn("browserbind: record visit step", "run", d.runID, "error", err)
		return
	}
	d.lastStep, d.stepSeq = d.step, step.Seq
}

// pauseStep marks the step the run stopped on as waiting for a person,
// recording the held act under it first so the step exists.
func (d *opRun) pauseStep(run storage.BrowserRun) {
	d.recordStep(run, d.currentURL)
	d.endSteps(run.ID, storage.VisitStepWaiting)
}

// resumeStep picks a waiting step back up.
func (d *opRun) resumeStep(runID string) {
	if err := d.o.store.ReopenBrowserVisitStep(d.ctx, runID); err != nil {
		d.o.logger.Warn("browserbind: reopen visit step", "run", d.runID, "error", err)
	}
}

// endSteps closes whatever step is still working.
func (d *opRun) endSteps(runID, state string) {
	if err := d.o.store.EndOpenBrowserVisitSteps(d.ctx, runID, state); err != nil {
		d.o.logger.Warn("browserbind: end visit steps", "run", d.runID, "error", err)
	}
}

// cleanStepText makes model text safe to show as one plain line: no control
// characters, no runs of space, no trailing period, at most maxStepText.
func cleanStepText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, ". ")
	if r := []rune(s); len(r) > maxStepText {
		cut := string(r[:maxStepText])
		if i := strings.LastIndexByte(cut, ' '); i > maxStepText/2 {
			cut = cut[:i]
		}
		s = cut
	}
	return s
}

// workingOn names a step after the site when the model gave no words.
func workingOn(pageURL string) string {
	u, err := url.Parse(pageURL)
	if err != nil || u.Hostname() == "" {
		return "Opening the page"
	}
	return "Working on " + strings.TrimPrefix(u.Hostname(), "www.")
}
