package agent_test

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/source"
)

// --- Resolver fakes -----------------------------------------------------------

// fakeEpistemics is a shared in-memory epistemic record: the reader reads what
// the writer wrote, so a later round sees an earlier round's committed needs and
// assertions. It stands in for the Postgres-backed runtimeadapt.Epistemics.
type fakeEpistemics struct {
	mu         sync.Mutex
	issues     map[string]agent.Issue
	needs      map[string]agent.InformationNeed
	assertions map[string]agent.Assertion
	evidence   []shadway.EvidenceRef
}

func newFakeEpistemics(seed ...agent.Issue) *fakeEpistemics {
	f := &fakeEpistemics{
		issues:     map[string]agent.Issue{},
		needs:      map[string]agent.InformationNeed{},
		assertions: map[string]agent.Assertion{},
	}
	for _, iss := range seed {
		f.issues[iss.ID] = iss
	}
	return f
}

func (f *fakeEpistemics) LoadWorkingSet(context.Context, string) (agent.EpistemicWorkingSet, agent.EpistemicStaging, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	issues := sortedIssues(f.issues)
	needs := sortedNeeds(f.needs)
	assertions := sortedAssertions(f.assertions)
	var ws agent.EpistemicWorkingSet
	for _, iss := range issues {
		if iss.State != agent.IssueResolved && iss.State != agent.IssueMoot {
			ws.ActiveIssueIDs = append(ws.ActiveIssueIDs, iss.ID)
		}
	}
	for _, n := range needs {
		if n.Status == agent.NeedOpen {
			ws.OpenNeedIDs = append(ws.OpenNeedIDs, n.ID)
		}
	}
	return ws, agent.EpistemicStaging{Issues: issues, Needs: needs, Assertions: assertions}, nil
}

func (f *fakeEpistemics) Apply(_ context.Context, _ string, staging agent.EpistemicStaging) (agent.EpistemicWorkingSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, iss := range staging.Issues {
		f.issues[iss.ID] = iss
	}
	for _, n := range staging.Needs {
		f.needs[n.ID] = n
	}
	for _, a := range staging.Assertions {
		f.assertions[a.ID] = a
	}
	f.evidence = append(f.evidence, staging.Evidence...)
	var ws agent.EpistemicWorkingSet
	for id := range f.issues {
		ws.ActiveIssueIDs = append(ws.ActiveIssueIDs, id)
	}
	sort.Strings(ws.ActiveIssueIDs)
	return ws, nil
}

func (f *fakeEpistemics) appliedAssertions() []agent.Assertion {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sortedAssertions(f.assertions)
}

func (f *fakeEpistemics) appliedEvidence() []shadway.EvidenceRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]shadway.EvidenceRef(nil), f.evidence...)
}

func sortedIssues(m map[string]agent.Issue) []agent.Issue {
	out := make([]agent.Issue, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedNeeds(m map[string]agent.InformationNeed) []agent.InformationNeed {
	out := make([]agent.InformationNeed, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedAssertions(m map[string]agent.Assertion) []agent.Assertion {
	out := make([]agent.Assertion, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

type fakeCatalog struct{ instances []source.Instance }

func (c fakeCatalog) Instances(context.Context, string) ([]source.Instance, error) {
	return c.instances, nil
}

// researchPlannerFunc scripts the plan pass by call index.
type researchPlannerFunc struct {
	mu   sync.Mutex
	fn   func(call int) agent.ResearchPlan
	call int
}

func (p *researchPlannerFunc) Plan(context.Context, shadway.Prompt) (agent.ResearchPlan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.call
	p.call++
	return p.fn(c), nil
}

// synthesizerFunc scripts the synthesis pass by call index.
type synthesizerFunc struct {
	mu   sync.Mutex
	fn   func(call int) agent.Synthesis
	call int
}

func (s *synthesizerFunc) Synthesize(context.Context, shadway.Prompt) (agent.Synthesis, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.call
	s.call++
	return s.fn(c), nil
}

// fakeRetriever records the searches and fetches it was asked to run and
// answers them from scripts. A search stages a candidate; a fetch returns an
// artifact with extracted text. Neither ever fails here — the resolver's own
// bounds and validation are what these tests exercise.
type fakeRetriever struct {
	mu       sync.Mutex
	searches []agent.RetrievalSearch
	fetches  []agent.RetrievalFetch

	searchResult func(req agent.RetrievalSearch) agent.RetrievalSearchResult
	fetchResult  func(req agent.RetrievalFetch) agent.RetrievalFetchResult
}

func (r *fakeRetriever) Search(_ context.Context, req agent.RetrievalSearch) (agent.RetrievalSearchResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.searches = append(r.searches, req)
	return r.searchResult(req), nil
}

func (r *fakeRetriever) Fetch(_ context.Context, req agent.RetrievalFetch) (agent.RetrievalFetchResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetches = append(r.fetches, req)
	return r.fetchResult(req), nil
}

func (r *fakeRetriever) searchCalls() []agent.RetrievalSearch {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.RetrievalSearch(nil), r.searches...)
}

func (r *fakeRetriever) fetchCalls() []agent.RetrievalFetch {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agent.RetrievalFetch(nil), r.fetches...)
}

// searchableInstance is a minimal active, searchable source instance the router
// will select for any need (it excludes no source class).
func searchableInstance(id string) source.Instance {
	return source.Instance{
		ID:     id,
		Kind:   source.KindGoogleDrive,
		Status: source.StatusActive,
		Descriptor: source.Descriptor{
			Kind:              source.KindGoogleDrive,
			Domains:           []source.InformationDomain{source.DomainAgreements},
			ObjectKinds:       []source.ObjectKind{"document"},
			Modes:             source.Modes{Search: true},
			Freshness:         source.FreshnessLive,
			AuthenticityFloor: epistemic.AuthenticityUnverified,
		},
	}
}

// resolverTask grants the drive instance as a source so the retrieval gateway
// allows a search against it.
func resolverTask(instanceID string) agent.Task {
	return agent.Task{
		ID:     "task-res",
		Family: "dispute",
		Goal:   "resolve the dispute",
		Mandate: shadway.Mandate{
			Version:   1,
			ExpiresAt: ref.Add(time.Hour),
			Sources:   []shadway.SourceGrant{{SourceInstanceID: instanceID}},
			Limits:    shadway.Limits{MaxRetrievals: 20, MaxRetrievalSpendNanoUSD: 1_000_000_000},
		},
		SourceGrants: []shadway.SourceBinding{{SourceInstanceID: instanceID, CredentialRef: "cred-src"}},
	}
}

func wireResolver(deps *agent.Deps, fe *fakeEpistemics, cat fakeCatalog, rp agent.ResearchPlanner, sy agent.Synthesizer, rt agent.Retriever) {
	deps.EpistemicReader = fe
	deps.EpistemicWriter = fe
	deps.SourceCatalog = cat
	deps.ResearchPlanner = rp
	deps.Synthesizer = sy
	deps.Retriever = rt
}

// TestResolverStagesThenFetches proves the two-pass loop: round 0 searches and
// stages a candidate, round 1 fetches that staged candidate, and the synthesizer
// records an assertion cited to the fetched artifact. The staged→fetch handoff
// across rounds is the property under test.
func TestResolverStagesThenFetches(t *testing.T) {
	const instanceID = "src_docs"
	candRef := source.Ref{SourceInstanceID: instanceID, ExternalID: "doc1"}

	fe := newFakeEpistemics(agent.Issue{
		ID: "iss_1", Question: "Is there a repayment clause?", Class: agent.ClaimContractualTerm, State: agent.IssueOpen,
	})
	cat := fakeCatalog{instances: []source.Instance{searchableInstance(instanceID)}}
	planner := &researchPlannerFunc{fn: func(call int) agent.ResearchPlan {
		if call == 0 {
			return agent.ResearchPlan{Searches: []agent.PlannedSearch{
				{SourceInstanceID: instanceID, Request: source.SearchRequest{Query: "repayment clause"}},
			}}
		}
		return agent.ResearchPlan{Fetches: []source.Ref{candRef}}
	}}
	synth := &synthesizerFunc{fn: func(call int) agent.Synthesis {
		if call == 0 {
			return agent.Synthesis{Verdict: agent.VerdictInsufficient}
		}
		return agent.Synthesis{
			Verdict:    agent.VerdictSufficient,
			Assertions: []agent.Assertion{{ID: "asr_1", Statement: "No express repayment clause", Class: agent.ClaimContractualTerm, Kind: agent.AssertedByModel, IssueID: "iss_1"}},
			EvidenceSpans: []agent.EvidenceSpan{
				{AssertionID: "asr_1", ArtifactID: "art_doc1", Role: agent.EvidenceSupports, Excerpt: "no repayment is required"},
			},
		}
	}}
	rt := &fakeRetriever{
		searchResult: func(req agent.RetrievalSearch) agent.RetrievalSearchResult {
			return agent.RetrievalSearchResult{
				Candidates: []source.Candidate{{Ref: candRef, Title: "Registration Agreement", Kind: "document"}},
				Record:     ledger.Retrieval{SourceInstanceID: req.Instance.ID, Allowed: true, CostNanoUSD: 1000},
			}
		},
		fetchResult: func(req agent.RetrievalFetch) agent.RetrievalFetchResult {
			return agent.RetrievalFetchResult{
				ArtifactID: "art_doc1",
				Text:       "The agreement says nothing about repayment.",
				Record:     ledger.Retrieval{SourceInstanceID: req.Instance.ID, Allowed: true, ArtifactID: "art_doc1", CostNanoUSD: 2000},
			}
		},
	}

	clock := fixedClock{t: ref}
	h := newHarnessWith(t, resolverTask(instanceID), nil, clock, agent.Config{}, func(d *agent.Deps) {
		wireResolver(d, fe, cat, planner, synth, rt)
	})
	handle := h.start(t, "task-res")
	out, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if out.Status != agent.StatusDone {
		t.Fatalf("status = %q; want done (%q)", out.Status, out.Summary)
	}

	// Exactly one search then exactly one fetch, and the fetch named the ref the
	// search staged — never fetched without first staging.
	if got := rt.searchCalls(); len(got) != 1 || got[0].Request.Query != "repayment clause" {
		t.Fatalf("searches = %+v; want one for the repayment clause", got)
	}
	fetches := rt.fetchCalls()
	if len(fetches) != 1 || fetches[0].Ref != candRef {
		t.Fatalf("fetches = %+v; want exactly one for the staged candidate %+v", fetches, candRef)
	}

	// The assertion was committed, linked to one evidence id, and the evidence
	// points at the fetched artifact.
	asserts := fe.appliedAssertions()
	if len(asserts) != 1 || asserts[0].ID != "asr_1" || len(asserts[0].Supports) != 1 {
		t.Fatalf("assertions = %+v; want asr_1 with one support", asserts)
	}
	ev := fe.appliedEvidence()
	if len(ev) != 1 || ev[0].ArtifactID != "art_doc1" || ev[0].ID != asserts[0].Supports[0] {
		t.Fatalf("evidence = %+v; want one span on art_doc1 linked to the assertion's support", ev)
	}

	// Both retrievals reached the ledger as their own kinds.
	kinds := map[agent.EventKind]int{}
	for _, e := range h.recorder.all() {
		kinds[e.EffectiveKind()]++
	}
	if kinds[agent.EventRetrievalSearched] != 1 || kinds[agent.EventRetrievalFetched] != 1 {
		t.Errorf("ledger retrieval kinds = %+v; want one searched and one fetched", kinds)
	}
}

// TestResolverRejectsUnstagedFetch proves a fetch of a ref no search staged is
// refused before the gateway: the retriever's Fetch is never called and a
// rejection is recorded.
func TestResolverRejectsUnstagedFetch(t *testing.T) {
	const instanceID = "src_docs"
	fe := newFakeEpistemics(agent.Issue{ID: "iss_1", Question: "q", Class: agent.ClaimContractualTerm, State: agent.IssueOpen})
	cat := fakeCatalog{instances: []source.Instance{searchableInstance(instanceID)}}
	// The planner fetches a ref that was never staged, then stops resolving.
	planner := &researchPlannerFunc{fn: func(int) agent.ResearchPlan {
		return agent.ResearchPlan{Fetches: []source.Ref{{SourceInstanceID: instanceID, ExternalID: "ghost"}}}
	}}
	synth := &synthesizerFunc{fn: func(int) agent.Synthesis { return agent.Synthesis{Verdict: agent.VerdictSufficient} }}
	rt := &fakeRetriever{
		searchResult: func(req agent.RetrievalSearch) agent.RetrievalSearchResult {
			return agent.RetrievalSearchResult{Record: ledger.Retrieval{SourceInstanceID: req.Instance.ID, Allowed: true}}
		},
		fetchResult: func(req agent.RetrievalFetch) agent.RetrievalFetchResult {
			return agent.RetrievalFetchResult{ArtifactID: "should_not_happen", Record: ledger.Retrieval{Allowed: true}}
		},
	}

	h := newHarnessWith(t, resolverTask(instanceID), nil, fixedClock{t: ref}, agent.Config{}, func(d *agent.Deps) {
		wireResolver(d, fe, cat, planner, synth, rt)
	})
	handle := h.start(t, "task-res")
	if _, err := handle.GetResult(); err != nil {
		t.Fatalf("GetResult: %v", err)
	}

	if got := rt.fetchCalls(); len(got) != 0 {
		t.Fatalf("fetches = %+v; want none — the ref was never staged", got)
	}
	sawRejection := false
	for _, e := range h.recorder.all() {
		if e.Note != "" && containsRejected(e.Note) {
			sawRejection = true
		}
	}
	if !sawRejection {
		t.Errorf("no research-rejected event recorded for the unstaged fetch")
	}
}

func containsRejected(note string) bool {
	const marker = "research plan rejected"
	return len(note) >= len(marker) && note[:len(marker)] == marker
}
