package agent

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// Discrepancy is one success criterion a DirectiveDone failed to satisfy: the
// planner declared the goal achieved, but the mandate's machine-checkable
// acceptance test ([shadway.Mandate].Success) disagrees for this fact. It is
// recorded, not swallowed — the whole point of success criteria is that a claim
// of success survives an objective check or is surfaced as a dispute.
type Discrepancy struct {
	// Fact is the criterion's world-fact key that did not check out.
	Fact string `json:"fact"`
	// Reason is a stable, greppable code for WHY, mirroring the ledger's
	// prose-free convention: "missing" (no such fact), "unverified" (the fact
	// exists but was never verified — asserted or conflicted, not confirmed), or
	// "out_of_bounds" (verified, but the value falls outside the criterion).
	Reason string `json:"reason"`
}

// Stable Discrepancy reason codes.
const (
	discrepancyMissing     = "missing"
	discrepancyUnverified  = "unverified"
	discrepancyOutOfBounds = "out_of_bounds"
)

// checkSuccess evaluates a mandate's success criteria against the task's world
// state and returns the criteria that are NOT met — empty when there are no
// criteria or all are satisfied. It is a pure function of its inputs (WorldState
// is a replay-stable ordered slice, and criteria are compared without map
// iteration), so it runs safely in the workflow body.
//
// A criterion is met only by a world fact that is (1) present, (2) VERIFIED —
// not merely asserted, and not conflicted — and (3) within the criterion's
// bound. Requiring verification is deliberate: success is judged against what
// the system CONFIRMED, never against what a source merely stated, the same
// asserted-vs-verified discipline Phase 4 draws for the ledger. A task whose
// criteria depend on an effect must therefore verify that effect (a read-after-
// write binding, or reconciliation of an ambiguous result) before it declares
// done — otherwise its own "done" is a discrepancy against unverified facts.
func checkSuccess(criteria []shadway.Constraint, w WorldState) []Discrepancy {
	var unmet []Discrepancy
	for _, c := range criteria {
		f, ok := factByKey(w, c.Key)
		switch {
		case !ok:
			unmet = append(unmet, Discrepancy{Fact: c.Key, Reason: discrepancyMissing})
		case f.Status != FactVerified:
			unmet = append(unmet, Discrepancy{Fact: c.Key, Reason: discrepancyUnverified})
		case !c.Satisfies(f.Value):
			unmet = append(unmet, Discrepancy{Fact: c.Key, Reason: discrepancyOutOfBounds})
		}
	}
	return unmet
}

// factByKey returns the first world fact under key, if any. Linear scan is right
// here: WorldState is a small ordered slice (a map would break replay), and the
// criteria set checked against it is likewise small.
func factByKey(w WorldState, key string) (Fact, bool) {
	for _, f := range w.Facts {
		if f.Key == key {
			return f, true
		}
	}
	return Fact{}, false
}

// describeDiscrepancies renders unmet criteria into a stable, human-readable
// line for the ledger note and the terminal outcome summary ("subscription_status
// (missing), price (out_of_bounds)"). Order follows the criteria as authored, so
// the rendering is deterministic.
func describeDiscrepancies(ds []Discrepancy) string {
	parts := make([]string, len(ds))
	for i, d := range ds {
		parts[i] = d.Fact + " (" + d.Reason + ")"
	}
	return strings.Join(parts, ", ")
}
