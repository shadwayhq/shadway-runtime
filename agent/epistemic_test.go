package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/epistemic"
)

// ev builds an EvidenceRef carrying only the fields ComputeStatus reads.
func ev(sc epistemic.SourceClass, auth epistemic.Authenticity, dir epistemic.Directness, fresh epistemic.FreshnessState, origin, counterparty string) shadway.EvidenceRef {
	return shadway.EvidenceRef{
		Quality: epistemic.Quality{
			SourceClass:  sc,
			Authenticity: auth,
			Directness:   dir,
			Freshness:    fresh,
		},
		OriginGroup:    origin,
		CounterpartyID: counterparty,
	}
}

func TestComputeStatus(t *testing.T) {
	signed := func(fresh epistemic.FreshnessState) shadway.EvidenceRef {
		return ev(epistemic.SourceSignedAgreement, epistemic.AuthenticityVerifiedOrigin, epistemic.DirectnessPrimary, fresh, "agreement", "")
	}
	cases := []struct {
		name        string
		class       ClaimClass
		supports    []shadway.EvidenceRef
		contradicts []shadway.EvidenceRef
		want        EpistemicStatus
	}{
		{
			name:  "no support is unsupported",
			class: ClaimContractualTerm,
			want:  StatusUnsupported,
		},
		{
			name:     "authoritative primary verified and fresh is established",
			class:    ClaimContractualTerm,
			supports: []shadway.EvidenceRef{signed(epistemic.FreshnessCurrent)},
			want:     StatusEstablished,
		},
		{
			name:     "authoritative but stale is stale",
			class:    ClaimContractualTerm,
			supports: []shadway.EvidenceRef{signed(epistemic.FreshnessStale)},
			want:     StatusStale,
		},
		{
			name:        "authoritative support and authoritative contradiction is disputed",
			class:       ClaimContractualTerm,
			supports:    []shadway.EvidenceRef{signed(epistemic.FreshnessCurrent)},
			contradicts: []shadway.EvidenceRef{ev(epistemic.SourceSignedAgreement, epistemic.AuthenticityVerifiedOrigin, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "amendment", "")},
			want:        StatusDisputed,
		},
		{
			name:        "authoritative contradiction with only weak support is contradicted",
			class:       ClaimContractualTerm,
			supports:    []shadway.EvidenceRef{ev(epistemic.SourceGeneralWeb, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "forum", "")},
			contradicts: []shadway.EvidenceRef{signed(epistemic.FreshnessCurrent)},
			want:        StatusContradicted,
		},
		{
			name:     "counterparty email is not authoritative for a contractual term",
			class:    ClaimContractualTerm,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceCorrespondence, epistemic.AuthenticityVerifiedCounterparty, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "nelson", "cpt_nelson")},
			want:     StatusPlausible,
		},
		{
			name:     "party's own correspondence establishes a statement by that party",
			class:    ClaimStatementByParty,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceCorrespondence, epistemic.AuthenticityVerifiedCounterparty, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "nelson", "cpt_nelson")},
			want:     StatusEstablished,
		},
		{
			name:     "account record establishes an account state",
			class:    ClaimAccountState,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceAccountRecord, epistemic.AuthenticityVerifiedOrigin, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "bursar", "")},
			want:     StatusEstablished,
		},
		{
			name:     "reported account record is not primary and stays uncertain",
			class:    ClaimAccountState,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceAccountRecord, epistemic.AuthenticityVerifiedOrigin, epistemic.DirectnessReported, epistemic.FreshnessCurrent, "bursar", "")},
			want:     StatusUncertain,
		},
		{
			name:  "two primary supports from distinct origins corroborate",
			class: ClaimEventOccurred,
			supports: []shadway.EvidenceRef{
				ev(epistemic.SourceGeneralWeb, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "site_a", ""),
				ev(epistemic.SourceSecondary, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "site_b", ""),
			},
			want: StatusCorroborated,
		},
		{
			name:  "two primary supports from one origin do not corroborate",
			class: ClaimEventOccurred,
			supports: []shadway.EvidenceRef{
				ev(epistemic.SourceGeneralWeb, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "press_release", ""),
				ev(epistemic.SourceSecondary, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "press_release", ""),
			},
			want: StatusPlausible,
		},
		{
			name:  "supports with no origin group cannot claim independence",
			class: ClaimEventOccurred,
			supports: []shadway.EvidenceRef{
				ev(epistemic.SourceGeneralWeb, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "", ""),
				ev(epistemic.SourceSecondary, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "", ""),
			},
			want: StatusPlausible,
		},
		{
			name:     "only a reported secondary source is uncertain",
			class:    ClaimEventOccurred,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceSecondary, epistemic.AuthenticityUnverified, epistemic.DirectnessReported, epistemic.FreshnessCurrent, "news", "")},
			want:     StatusUncertain,
		},
		{
			name:     "any support makes a user circumstance plausible",
			class:    ClaimUserCircumstance,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceSecondary, epistemic.AuthenticityUnverified, epistemic.DirectnessReported, epistemic.FreshnessCurrent, "note", "")},
			want:     StatusPlausible,
		},
		{
			name:        "a primary contradiction disputes an otherwise established claim",
			class:       ClaimContractualTerm,
			supports:    []shadway.EvidenceRef{signed(epistemic.FreshnessCurrent)},
			contradicts: []shadway.EvidenceRef{ev(epistemic.SourceGeneralWeb, epistemic.AuthenticityUnverified, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "forum", "")},
			want:        StatusDisputed,
		},
		{
			name:     "government authority establishes an institution policy",
			class:    ClaimInstitutionPolicy,
			supports: []shadway.EvidenceRef{ev(epistemic.SourceGovernmentAuthority, epistemic.AuthenticityVerifiedOrigin, epistemic.DirectnessPrimary, epistemic.FreshnessCurrent, "nsf", "")},
			want:     StatusEstablished,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeStatus(tc.class, tc.supports, tc.contradicts)
			if got != tc.want {
				t.Fatalf("ComputeStatus(%s) = %q, want %q", tc.class, got, tc.want)
			}
		})
	}
}

func TestIssueProject(t *testing.T) {
	const nelson = "cpt_nelson"

	cases := []struct {
		name     string
		issue    Issue
		signals  []IssueSignal
		want     IssueState
		wantAnsw string
	}{
		{
			name:  "asking moves open to awaiting response",
			issue: Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueOpen},
			want:  IssueAwaitingResponse,
		},
		{
			name:    "an acknowledgement is a response not an answer",
			issue:   Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueAwaitingResponse},
			signals: []IssueSignal{{FromCounterpartyID: nelson, IssueID: "iss_1", Substantive: false, EvidenceID: "evd_reply"}},
			want:    IssueResponseReceived,
		},
		{
			name:     "a substantive reply answers the issue",
			issue:    Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueAwaitingResponse},
			signals:  []IssueSignal{{FromCounterpartyID: nelson, IssueID: "iss_1", Substantive: true, EvidenceID: "evd_answer"}},
			want:     IssueAnswered,
			wantAnsw: "evd_answer",
		},
		{
			name:    "a substantive reply to the wrong issue is only a response",
			issue:   Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueAwaitingResponse},
			signals: []IssueSignal{{FromCounterpartyID: nelson, IssueID: "iss_2", Substantive: true, EvidenceID: "evd_other"}},
			want:    IssueResponseReceived,
		},
		{
			name:    "a reply from someone else does not move the issue",
			issue:   Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueAwaitingResponse},
			signals: []IssueSignal{{FromCounterpartyID: "cpt_other", IssueID: "iss_1", Substantive: true, EvidenceID: "evd_x"}},
			want:    IssueAwaitingResponse,
		},
		{
			name:    "resolved is terminal",
			issue:   Issue{ID: "iss_1", AskedOf: nelson, State: IssueResolved},
			signals: []IssueSignal{{FromCounterpartyID: nelson, IssueID: "iss_1", Substantive: true, EvidenceID: "evd_answer"}},
			want:    IssueResolved,
		},
		{
			name:    "moot is terminal",
			issue:   Issue{ID: "iss_1", AskedOf: nelson, State: IssueMoot},
			signals: []IssueSignal{{FromCounterpartyID: nelson, IssueID: "iss_1", Substantive: true, EvidenceID: "evd_answer"}},
			want:    IssueMoot,
		},
		{
			name:  "an issue never moves backwards",
			issue: Issue{ID: "iss_1", AskedOf: nelson, AskedEvidenceID: "evd_ask", State: IssueAnswered, AnsweredEvidenceID: "evd_first"},
			signals: []IssueSignal{
				{FromCounterpartyID: nelson, IssueID: "iss_1", Substantive: false, EvidenceID: "evd_later"},
			},
			want:     IssueAnswered,
			wantAnsw: "evd_first",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.issue.Project(tc.signals)
			if got.State != tc.want {
				t.Fatalf("Project state = %q, want %q", got.State, tc.want)
			}
			if tc.wantAnsw != "" && got.AnsweredEvidenceID != tc.wantAnsw {
				t.Fatalf("Project answered evidence = %q, want %q", got.AnsweredEvidenceID, tc.wantAnsw)
			}
		})
	}
}

func TestEpistemicEnumsValid(t *testing.T) {
	if !ClaimContractualTerm.Valid() || ClaimClass("nope").Valid() {
		t.Fatal("claim class validity is wrong")
	}
	if !StatusEstablished.Valid() || EpistemicStatus("nope").Valid() {
		t.Fatal("status validity is wrong")
	}
	if !IssueAwaitingResponse.Valid() || IssueState("nope").Valid() {
		t.Fatal("issue state validity is wrong")
	}
	if !AssertedByModel.Valid() || AssertionKind("nope").Valid() {
		t.Fatal("assertion kind validity is wrong")
	}
	if !NeedOpen.Valid() || NeedStatus("nope").Valid() {
		t.Fatal("need status validity is wrong")
	}
}
