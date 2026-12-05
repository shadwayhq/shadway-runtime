package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// TestSignalsEmptyStateEmitsNothing pins the golden-safety property: a task with
// no epistemic state produces no signal keys, so absence reads as zero and the
// compiler adds nothing to Meta.
func TestSignalsEmptyStateEmitsNothing(t *testing.T) {
	if got := Signals(State{}); len(got) != 0 {
		t.Fatalf("empty state produced %d signals, want none: %v", len(got), got)
	}
}

// TestSignalsCountCaseComplexity proves each signal reads the right slice of
// state, that a status the case does not exhibit is omitted rather than zeroed,
// and that independent-sources counts distinct origins rather than raw evidence.
func TestSignalsCountCaseComplexity(t *testing.T) {
	high := shadway.Consequence{Level: shadway.ConsequenceHigh}
	crit := shadway.Consequence{Level: shadway.ConsequenceCritical}
	st := State{
		PlanFailures:   2,
		Counterparties: []Counterparty{{ID: "finaid"}, {ID: "bursar"}},
		Epistemic:      EpistemicWorkingSet{ResolverRoundsTotal: 3},
		Staging: EpistemicStaging{
			Issues: []Issue{
				{ID: "iss_1", State: IssueOpen},
				{ID: "iss_2", State: IssueAwaitingResponse},
				{ID: "iss_3", State: IssueResolved}, // neither open nor awaiting
			},
			Assertions: []Assertion{
				{ID: "asr_1", Status: StatusDisputed},
				{ID: "asr_2", Status: StatusUnsupported},
				{ID: "asr_3", Status: StatusEstablished}, // not counted
			},
			Evidence: []shadway.EvidenceRef{
				// Two spans from one origin corroborate nothing: they are one source.
				{ID: "evd_1", OriginGroup: "doc-A", Quality: epistemic.Quality{Freshness: epistemic.FreshnessCurrent}},
				{ID: "evd_2", OriginGroup: "doc-A", Quality: epistemic.Quality{Freshness: epistemic.FreshnessStale}},
				{ID: "evd_3", OriginGroup: "doc-B", Quality: epistemic.Quality{Freshness: epistemic.FreshnessCurrent}},
			},
		},
		History: []Event{
			{Consequence: &high},
			{Consequence: &crit},
			{Consequence: nil}, // an unassessed action does not lower the max
		},
	}

	got := Signals(st)
	want := map[string]string{
		SignalIssuesOpen:            "1",
		SignalIssuesAwaiting:        "1",
		SignalAssertionsDisputed:    "1",
		SignalAssertionsUnsupported: "1",
		SignalEvidenceCount:         "3",
		SignalEvidenceStale:         "1",
		SignalIndependentSources:    "2",
		SignalCounterparties:        "2",
		SignalResolverRounds:        "3",
		SignalPlanFailures:          "2",
		SignalMaxConsequence:        "critical",
	}
	if len(got) != len(want) {
		t.Fatalf("signal set = %v, want %v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
	// A status the case does not exhibit must be absent, not "0".
	if _, ok := got[SignalAssertionsContradicted]; ok {
		t.Errorf("contradicted should be absent when no assertion is contradicted")
	}
}
