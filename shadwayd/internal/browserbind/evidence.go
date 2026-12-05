package browserbind

import (
	"encoding/json"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// A completed run is graded by what it did, because the job's finish check
// counts its evidence as proof that a step happened. The browsing model's own
// report is never that proof: it is a model's account of untrusted pages. What
// counts is what the runtime itself recorded: page text it captured, at an
// address and a time, kept with the run.
//
//   - A run whose every step only read, navigated, or filled a field changed
//     nothing. It is an observation: its captures are its evidence, and the
//     job may count it toward any step it arrived during.
//   - A run that changed something proves the change only with text captured
//     after its last change (the confirmation page), so captures from before
//     the change are left out.
//   - A payment, agreement, or deletion is never proven by the run that made
//     it: a page saying "done" is not enough for those. It stays unconfirmed
//     until something independent shows it.

// maxGradedEffects bounds the steps read to grade a run; it is above any
// run's step budget.
const maxGradedEffects = 1000

// runEvidence grades the run and returns the ids of the captures that prove
// its outcome, and whether it only observed. Any read error leaves the run
// unproven: grading fails closed.
func (d *opRun) runEvidence() (evidence []string, observed bool) {
	effects, err := d.o.store.ListRecentOperationEffects(d.ctx, d.h.Op().ID, maxGradedEffects)
	if err != nil {
		d.o.logger.Warn("browserbind: read steps to grade the run", "run", d.runID, "error", err)
		return nil, false
	}
	caps, err := d.o.store.ListBrowserCaptures(d.ctx, d.runID)
	if err != nil {
		d.o.logger.Warn("browserbind: read captures to grade the run", "run", d.runID, "error", err)
		return nil, false
	}
	return gradeRun(effects, caps)
}

// gradeRun is runEvidence's decision, apart from the reads.
func gradeRun(effects []storage.OperationEffect, caps []storage.BrowserCapture) (evidence []string, observed bool) {
	var (
		wrote     bool
		lastWrite time.Time
	)
	for _, e := range effects {
		if !changedWorld(e) {
			continue
		}
		class := gatedClass(e)
		if class == ClassReadNavigation || class == ClassFormPreparation {
			continue
		}
		switch class {
		case ClassFinancial, ClassCommitment, ClassDestructive:
			return nil, false
		}
		wrote = true
		if at := effectTime(e); at.After(lastWrite) {
			lastWrite = at
		}
	}
	for _, c := range caps {
		if !wrote || c.CreatedAt.After(lastWrite) {
			evidence = append(evidence, c.ID)
		}
	}
	return evidence, !wrote && len(evidence) > 0
}

// gatedClass reads the class a step was gated as. A step whose class can't
// be read is taken as the fail-closed class: it may have changed something.
func gatedClass(e storage.OperationEffect) EffectClass {
	var p struct {
		Class string `json:"class"`
	}
	if err := json.Unmarshal(e.Params, &p); err != nil {
		return ClassPotentiallyConsequential
	}
	if c, ok := parseClass(p.Class); ok {
		return c
	}
	return ClassPotentiallyConsequential
}

// changedWorld reports whether a step may have taken effect: it was sent to
// the page and not known to have failed. An unknown outcome counts.
func changedWorld(e storage.OperationEffect) bool {
	if e.DispatchingAt == nil {
		return false
	}
	return !(e.Status == storage.EffectResolved && e.Resolution == storage.ResolutionNotApplied)
}

func effectTime(e storage.OperationEffect) time.Time {
	if e.ResolvedAt != nil {
		return *e.ResolvedAt
	}
	return *e.DispatchingAt
}
