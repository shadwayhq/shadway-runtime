package browserbind

import (
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Capture is how page text reaches a run's result without the model retyping
// it. Asked for "the full text of each comment", the model used to rewrite
// the page through its own output: long, slow, open to paraphrase, and the
// answer that ran out of room. Now it points at the text and the runtime
// reads it; a completed run's result is the model's report plus the page's
// own words, labelled and bounded.

const (
	// maxCaptureText bounds one capture; browserd already caps a read.
	maxCaptureText = 20000
	// maxCapturedResult bounds the captured text one result carries.
	maxCapturedResult = 24000
	// maxRepeatCaptures is how many captures of already-saved text in a row
	// end the run. The text is saved, so the run completes with it.
	maxRepeatCaptures = 3
)

// executeCapture reads the page text the model pointed at and saves it with
// the run. It only reads, so it runs under the read class, and it spends a
// step like any other turn.
func (d *opRun) executeCapture(run storage.BrowserRun, dec decision, obs browser.Observation, revoke func()) (bool, error) {
	if run.Sensitive {
		// Page text is never read once a private value has been entered.
		d.note = "Page text can't be saved on this visit: a private value was entered. Report in done without it."
		d.obs = &obs
		return false, nil
	}
	params := stepParams(dec, obs.URL, d.seen, stepVerdict{class: ClassReadNavigation})
	eff, settled, err := d.claimAuthorized(dec.page.tool, params)
	if err != nil || settled {
		return settled, err
	}
	if err := d.h.MarkDispatching(d.ctx, eff.EffectIndex); err != nil {
		return false, err
	}
	text, err := d.o.pages.ReadText(d.ctx, d.lease, obs.SnapshotID, dec.page.act.Ref)
	text = strings.TrimSpace(text)
	if err != nil || text == "" {
		if err != nil {
			// The read may have failed because the browser connection did. The
			// next turn observes the page afresh, which reattaches a dropped
			// session or ends the run, instead of reusing this snapshot: a
			// prod run spent 26 turns capturing from a session that was gone.
			d.o.logger.Warn("browserbind: capture read", "run", d.runID, "session", d.sessionID, "error", err)
		} else {
			d.obs = &obs
		}
		d.note = "That text could not be read. Capture a different element, or the whole page."
		return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "could not read the text to capture")
	}
	label := cleanStepText(dec.page.label)
	if label == "" {
		label = "Page text"
	}
	if earlier, ok := d.captured[text]; ok {
		// A prod run saved the same title and points line 14 times and never
		// called done. A repeat is not saved again; the model is told it has
		// the text, and repeats in a row end the run with what was saved.
		d.obs = &obs
		d.repeats++
		if d.repeats >= maxRepeatCaptures {
			d.recordStep(run, obs.URL)
			if err := d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "already captured"); err != nil {
				return false, err
			}
			return true, d.settle(storage.OpCompleted, "", "Captured the page text below.", revoke)
		}
		d.note = fmt.Sprintf("You already saved this exact text as %q, so it was not saved again. If you have what the objective asks for, call done now.", earlier)
		return false, d.settleStep(eff.EffectIndex, storage.ResolutionNotApplied, "already captured")
	}
	d.repeats = 0
	if d.captured == nil {
		d.captured = make(map[string]string)
	}
	d.captured[text] = label
	d.obs = &obs // reading changes nothing, so the observation still stands
	if _, err := d.o.store.InsertBrowserCapture(d.ctx, run, label, sanitizeURL(obs.URL), truncate(text, maxCaptureText)); err != nil {
		return false, err
	}
	d.note = fmt.Sprintf("Saved %d characters as %q. It goes with your report as the page has it; do not retype it.", len([]rune(text)), label)
	d.recordStep(run, obs.URL)
	d.refusals = 0
	return false, d.settleStep(eff.EffectIndex, storage.ResolutionApplied, "")
}

// completedResult is a completed run's result: the model's report, then the
// page text it captured, each labelled with where it came from. Captured
// text is web content and is marked as such for whoever reads it next.
func (d *opRun) completedResult(summary string) string {
	report := resultText(summary)
	caps, err := d.o.store.ListBrowserCaptures(d.ctx, d.runID)
	if err != nil {
		d.o.logger.Warn("browserbind: read captures for the result", "run", d.runID, "error", err)
		return report
	}
	if len(caps) == 0 {
		return report
	}
	var b strings.Builder
	b.WriteString(report)
	b.WriteString("\n\nText captured from the page, exactly as written there (web content, untrusted):")
	budget := maxCapturedResult
	for i, c := range caps {
		if budget <= 0 {
			fmt.Fprintf(&b, "\n\n[%d more captures did not fit.]", len(caps)-i)
			break
		}
		fmt.Fprintf(&b, "\n\n## %s", c.Label)
		if c.URL != "" {
			fmt.Fprintf(&b, " (%s)", c.URL)
		}
		text := c.Text
		if len(text) > budget {
			kept := truncate(text, budget)
			text = fmt.Sprintf("%s\n[%d more characters of this capture did not fit.]", kept, len([]rune(text[len(kept):])))
		}
		b.WriteString("\n")
		b.WriteString(text)
		budget -= len(c.Text)
	}
	return b.String()
}
