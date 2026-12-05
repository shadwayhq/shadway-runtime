package retrieval

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/source"
)

func gmailInstance() source.Instance {
	return source.Instance{
		ID:     "src_gmail_1",
		OrgID:  "org_1",
		Kind:   source.KindGmail,
		Status: source.StatusActive,
		Scope:  source.Scope{Include: map[string][]string{"labels": {"UIC", "Finance"}}},
		Descriptor: source.Descriptor{
			Kind:  source.KindGmail,
			Modes: source.Modes{Search: true},
		},
	}
}

func grantedMandate() shadway.Mandate {
	return shadway.Mandate{
		Version:   3,
		ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		Sources: []shadway.SourceGrant{
			{SourceInstanceID: "src_gmail_1", Scope: source.Scope{Include: map[string][]string{"labels": {"UIC"}}}},
		},
	}
}

func TestEvaluate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)
	uic := source.Scope{Include: map[string][]string{"labels": {"UIC"}}}

	cases := []struct {
		name       string
		mandate    func(m *shadway.Mandate)
		instance   func(i *source.Instance)
		req        Request
		state      RetrievalState
		wantAllow  bool
		wantReason string
	}{
		{
			name:       "search inside grant",
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantAllow:  true,
			wantReason: ReasonAllowed,
		},
		{
			name:       "fetch needs no search mode",
			instance:   func(i *source.Instance) { i.Descriptor.Modes = source.Modes{} },
			req:        Request{Kind: KindFetch, SourceInstanceID: "src_gmail_1", Now: now},
			wantAllow:  true,
			wantReason: ReasonAllowed,
		},
		{
			name:       "instance not in mandate",
			mandate:    func(m *shadway.Mandate) { m.Sources = nil },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonNoSource,
		},
		{
			name:       "wrong instance record supplied",
			instance:   func(i *source.Instance) { i.ID = "src_other" },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonInstanceMismatch,
		},
		{
			name:       "disabled instance",
			instance:   func(i *source.Instance) { i.Status = source.StatusDisabled },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonSourceDisabled,
		},
		{
			name:       "instance awaiting reconnection",
			instance:   func(i *source.Instance) { i.Status = source.StatusRequiresAction },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonSourceRequiresAction,
		},
		{
			name:       "request wider than grant",
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Now: now},
			wantReason: ReasonScopeExceeded,
		},
		{
			name: "request for a label outside the grant",
			req: Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Now: now,
				Scope: source.Scope{Include: map[string][]string{"labels": {"Finance"}}}},
			wantReason: ReasonScopeExceeded,
		},
		{
			name:       "mode the adapter did not declare",
			req:        Request{Kind: KindQuery, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonModeUnsupported,
		},
		{
			name:       "expired mandate",
			mandate:    func(m *shadway.Mandate) { m.ExpiresAt = now },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			wantReason: ReasonMandateExpired,
		},
		{
			name:       "empty request",
			req:        Request{Now: now},
			wantReason: ReasonInvalidRequest,
		},
		{
			name:       "retrieval count budget exhausted",
			mandate:    func(m *shadway.Mandate) { m.Limits.MaxRetrievals = 3 },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			state:      RetrievalState{RetrievalCount: 3},
			wantReason: ReasonRetrievalsExhausted,
		},
		{
			name:       "retrieval count budget with room to spare",
			mandate:    func(m *shadway.Mandate) { m.Limits.MaxRetrievals = 3 },
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			state:      RetrievalState{RetrievalCount: 2},
			wantAllow:  true,
			wantReason: ReasonAllowed,
		},
		{
			name:       "retrieval spend budget exhausted",
			mandate:    func(m *shadway.Mandate) { m.Limits.MaxRetrievalSpendNanoUSD = 500_000_000 },
			req:        Request{Kind: KindFetch, SourceInstanceID: "src_gmail_1", Now: now},
			state:      RetrievalState{RetrievalSpentNanoUSD: 500_000_000},
			wantReason: ReasonRetrievalSpent,
		},
		{
			name:       "corrupt negative retrieval tally fails closed",
			req:        Request{Kind: KindSearch, SourceInstanceID: "src_gmail_1", Scope: uic, Now: now},
			state:      RetrievalState{RetrievalCount: -1},
			wantReason: ReasonInvalidState,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, inst := grantedMandate(), gmailInstance()
			if tc.mandate != nil {
				tc.mandate(&m)
			}
			if tc.instance != nil {
				tc.instance(&inst)
			}
			d := Evaluate(m, inst, tc.req, tc.state)
			if d.Allow != tc.wantAllow || d.Reason != tc.wantReason {
				t.Fatalf("decision = %+v, want allow=%v reason=%q", d, tc.wantAllow, tc.wantReason)
			}
			if d.MandateVersion != 3 {
				t.Errorf("mandate version = %d, want 3", d.MandateVersion)
			}
		})
	}
}

// TestEvaluateEffectiveScopeIsTheIntersection proves the adapter is handed
// request ∩ grant ∩ instance, so a grant can never widen the instance
// ceiling and a request can never widen the grant.
func TestEvaluateEffectiveScopeIsTheIntersection(t *testing.T) {
	t.Parallel()
	m := grantedMandate()
	m.Sources[0].Scope = source.Scope{Include: map[string][]string{"labels": {"UIC", "Personal"}}}
	inst := gmailInstance()
	inst.Scope.Exclude = map[string][]string{"folders": {"Trash"}}

	d := Evaluate(m, inst, Request{
		Kind: KindSearch, SourceInstanceID: inst.ID, Now: time.Now(),
		Scope: source.Scope{Include: map[string][]string{"labels": {"UIC", "Personal"}}},
	}, RetrievalState{})
	if !d.Allow {
		t.Fatalf("denied: %s", d.Reason)
	}
	if got := d.EffectiveScope.Include["labels"]; len(got) != 1 || got[0] != "UIC" {
		t.Errorf("labels = %v, want [UIC] (Personal is outside the instance ceiling)", got)
	}
	if got := d.EffectiveScope.Exclude["folders"]; len(got) != 1 || got[0] != "Trash" {
		t.Errorf("excluded folders = %v, want [Trash]", got)
	}
}
