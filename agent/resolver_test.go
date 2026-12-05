package agent

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"
)

func cand(instance, external string) source.Candidate {
	return source.Candidate{Ref: source.Ref{SourceInstanceID: instance, ExternalID: external}}
}

func TestValidatePlanKeepsOnlyStagedAndRouted(t *testing.T) {
	staged := []source.Candidate{cand("src_web", "a"), cand("src_web", "b")}
	routes := []retrieval.Route{
		{NeedID: "ned_1", SourceInstanceIDs: []string{"src_web", "src_gmail"}},
	}
	plan := ResearchPlan{
		Fetches: []source.Ref{
			{SourceInstanceID: "src_web", ExternalID: "a"}, // staged: kept
			{SourceInstanceID: "src_web", ExternalID: "z"}, // never staged: dropped
		},
		Searches: []PlannedSearch{
			{SourceInstanceID: "src_web"},    // routed: kept
			{SourceInstanceID: "src_secret"}, // not routed: dropped
		},
	}

	got := validatePlan(plan, staged, routes)

	wantFetches := []source.Ref{{SourceInstanceID: "src_web", ExternalID: "a"}}
	if !reflect.DeepEqual(got.Fetches, wantFetches) {
		t.Errorf("fetches = %+v; want only the staged ref %+v", got.Fetches, wantFetches)
	}
	if len(got.Searches) != 1 || got.Searches[0].SourceInstanceID != "src_web" {
		t.Errorf("searches = %+v; want only the routed instance", got.Searches)
	}
	wantRejected := []PlanRejection{
		{Ref: source.Ref{SourceInstanceID: "src_web", ExternalID: "z"}, Reason: RejectUnstagedRef},
		{Instance: "src_secret", Reason: RejectUnroutedInstance},
	}
	if !reflect.DeepEqual(got.Rejected, wantRejected) {
		t.Errorf("rejected = %+v; want %+v", got.Rejected, wantRejected)
	}
}

func TestResolverShouldStop(t *testing.T) {
	openDisconfirming := []InformationNeed{{ID: "ned_d", Disconfirming: true, Status: NeedOpen}}
	attemptedDisconfirming := []InformationNeed{{ID: "ned_d", Disconfirming: true, Status: NeedUnsatisfiableThisWake}}

	cases := []struct {
		name            string
		verdict         ResearchVerdict
		needs           []InformationNeed
		roundsRemaining int
		want            bool
	}{
		{"insufficient never stops", VerdictInsufficient, nil, 3, false},
		{"sufficient with nothing open stops", VerdictSufficient, nil, 3, true},
		{"sufficient but open disconfirming and rounds left keeps going", VerdictSufficient, openDisconfirming, 2, false},
		{"sufficient with open disconfirming but no rounds left stops", VerdictSufficient, openDisconfirming, 0, true},
		{"sufficient with disconfirming already attempted stops", VerdictSufficient, attemptedDisconfirming, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolverShouldStop(tc.verdict, tc.needs, tc.roundsRemaining); got != tc.want {
				t.Errorf("resolverShouldStop = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestDeriveNeedsCoversUnansweredIssuesOnly(t *testing.T) {
	issues := []Issue{
		{ID: "iss_open", Question: "owe the funds?", Class: ClaimContractualTerm, State: IssueOpen},
		{ID: "iss_served", Question: "balance?", Class: ClaimAccountState, State: IssueAwaitingResponse},
		{ID: "iss_answered", Question: "who filed?", State: IssueAnswered},
		{ID: "iss_moot", Question: "old question", State: IssueMoot},
	}
	existing := []InformationNeed{
		{ID: "ned_x", IssueID: "iss_served", Status: NeedOpen},
	}
	newID := func(issueID string) string { return "ned_for_" + issueID }

	got := deriveNeeds(issues, existing, newID)

	if len(got) != 1 {
		t.Fatalf("derived %d needs; want exactly one (for iss_open): %+v", len(got), got)
	}
	n := got[0]
	if n.IssueID != "iss_open" || n.ID != "ned_for_iss_open" || n.Status != NeedOpen {
		t.Errorf("derived need = %+v; want an open need for iss_open with the minted id", n)
	}
	// A contractual-term issue must route only to sources that can yield a
	// signed agreement, never the whole catalog.
	wantClasses := []epistemic.SourceClass{epistemic.SourceSignedAgreement}
	if !reflect.DeepEqual(n.RequiredClasses, wantClasses) {
		t.Errorf("required classes = %v; want %v", n.RequiredClasses, wantClasses)
	}
}

func TestDeriveNeedsIsIdempotentOnceDerived(t *testing.T) {
	issues := []Issue{{ID: "iss_1", Question: "q", State: IssueOpen}}
	newID := func(issueID string) string { return "ned_for_" + issueID }

	first := deriveNeeds(issues, nil, newID)
	// Feeding the derived need back as existing must not derive it again.
	second := deriveNeeds(issues, first, newID)
	if len(second) != 0 {
		t.Errorf("second pass derived %d needs; want 0 once the issue is already served", len(second))
	}
}
