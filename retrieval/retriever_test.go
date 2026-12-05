package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/memsource"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// resolver records every credential it was asked for, so a test can prove a
// denied request never resolved one.
type resolver struct {
	src *memsource.Source

	mu   sync.Mutex
	refs []string
}

func (r *resolver) Source(_ context.Context, _ source.Instance, credentialRef string, _ artifact.Scope) (source.EvidenceSource, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs = append(r.refs, credentialRef)
	return r.src, nil
}

// sink stores bodies by artifact id and keeps them content-hashed.
type sink struct {
	mu   sync.Mutex
	rows map[string]artifact.Artifact
}

func (s *sink) IngestArtifact(_ context.Context, c artifact.Create, p artifact.Pending) (artifact.Artifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.rows[c.ID]; ok {
		return existing, nil
	}
	rc, err := p.Content.Open()
	if err != nil {
		return artifact.Artifact{}, err
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, rc)
	if err != nil {
		return artifact.Artifact{}, err
	}
	a := artifact.Artifact{
		ID: c.ID, OrgID: c.Scope.OrgID, Mode: c.Scope.Mode, MandateID: c.Scope.MandateID, TaskID: c.TaskID,
		Kind: c.Kind, MediaType: c.MediaType, Filename: c.Filename, SizeBytes: n,
		SHA256: hex.EncodeToString(h.Sum(nil)), Source: c.Source, State: artifact.StateReady,
	}
	if s.rows == nil {
		s.rows = map[string]artifact.Artifact{}
	}
	s.rows[c.ID] = a
	return a, nil
}

func policyCorpus() *memsource.Source {
	s := memsource.New(source.Descriptor{
		Kind:                  source.KindPolicyCorpus,
		Domains:               []source.InformationDomain{source.DomainPolicy},
		ObjectKinds:           []artifact.Kind{artifact.KindDocument},
		Freshness:             source.FreshnessStatic,
		PossibleSourceClasses: []epistemic.SourceClass{epistemic.SourceInstitutionPolicy},
		AuthenticityFloor:     epistemic.AuthenticityVerifiedOrigin,
	},
		memsource.Object{ExternalID: "pol_withdrawal", Title: "Withdrawal and refund policy",
			Text:  "A student who withdraws after the tenth day owes the full balance. " + strings.Repeat("More policy text. ", 100),
			Attrs: map[string]string{"folder": "policies"}, CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			Security: artifact.SourceSecurity{Classification: artifact.ClassificationInternal}},
		memsource.Object{ExternalID: "pol_housing", Title: "Housing policy",
			Text:  "Housing withdrawal terms.",
			Attrs: map[string]string{"folder": "housing"}, CreatedAt: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)},
	)
	s.SearchCostNanoUSD = 1_000_000
	s.FetchCostNanoUSD = 2_000_000
	return s
}

func corpusInstance() source.Instance {
	return source.Instance{
		ID: "src_policy_1", OrgID: "org_1", Kind: source.KindPolicyCorpus, Status: source.StatusActive,
		Descriptor: policyCorpus().Descriptor(),
	}
}

func newRetriever(t *testing.T, res *resolver, st *sink) *Retriever {
	t.Helper()
	r, err := New(Deps{
		Sources: res, Artifacts: st, Clock: fixedClock{time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)},
		NewArtifactID: func(op string) string { return "art_" + op },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func TestRetrieverSearchThenFetch(t *testing.T) {
	t.Parallel()
	res := &resolver{src: policyCorpus()}
	st := &sink{}
	r := newRetriever(t, res, st)
	inst := corpusInstance()
	call := Call{
		Mandate: shadway.Mandate{Version: 2, Sources: []shadway.SourceGrant{
			{SourceInstanceID: inst.ID, Scope: source.Scope{Include: map[string][]string{"folder": {"policies"}}}},
		}},
		Bindings:    []shadway.SourceBinding{{SourceInstanceID: inst.ID, CredentialRef: "cred_policy"}},
		Instance:    inst,
		Scope:       artifact.Scope{OrgID: "org_1", Mode: "test", MandateID: "mnd_1"},
		TaskID:      "task_1",
		OperationID: "op_fetch_1",
	}

	got, rec, err := r.Search(context.Background(), call, source.SearchRequest{
		Query: "withdrawal", Scope: source.Scope{Include: map[string][]string{"folder": {"policies"}}},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got.Candidates) != 1 || got.Candidates[0].Ref.ExternalID != "pol_withdrawal" {
		t.Fatalf("candidates = %+v, want only the policies-folder hit", got.Candidates)
	}
	if got.Candidates[0].Ref.SourceInstanceID != inst.ID {
		t.Errorf("candidate ref instance = %q, want %q stamped by the runtime", got.Candidates[0].Ref.SourceInstanceID, inst.ID)
	}
	if rec.Allowed != true || rec.CandidateCount != 1 || len(rec.CandidateRefHashes) != 1 || rec.CostNanoUSD != 1_000_000 || rec.QueryDigest == "" {
		t.Errorf("search record = %+v", rec)
	}
	if res.refs[0] != "cred_policy" {
		t.Errorf("adapter resolved with %q, want cred_policy", res.refs[0])
	}
	if len(st.rows) != 0 {
		t.Fatalf("search stored %d artifacts; candidates must never become artifacts", len(st.rows))
	}

	a, frec, err := r.Fetch(context.Background(), call, got.Candidates[0].Ref, source.FetchOptions{WantText: true})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if a.ID != "art_op_fetch_1" || a.Source.SourceInstanceID != inst.ID || a.Source.ExternalID != "pol_withdrawal" {
		t.Errorf("artifact = %+v", a)
	}
	if a.Source.RetrievedAt.IsZero() || a.Source.Security.Classification != artifact.ClassificationInternal {
		t.Errorf("artifact source = %+v; want retrieved_at stamped and security carried", a.Source)
	}
	if !frec.Allowed || frec.ArtifactID != a.ID || frec.SHA256 != a.SHA256 || frec.CostNanoUSD != 2_000_000 || frec.RefHash == "" {
		t.Errorf("fetch record = %+v", frec)
	}

	// A replayed fetch under the same operation returns the same artifact.
	again, _, err := r.Fetch(context.Background(), call, got.Candidates[0].Ref, source.FetchOptions{})
	if err != nil {
		t.Fatalf("Fetch again: %v", err)
	}
	if again.ID != a.ID || again.SHA256 != a.SHA256 {
		t.Errorf("replayed fetch = %+v, want %+v", again, a)
	}
}

func TestRetrieverDeniesWithoutResolvingCredentials(t *testing.T) {
	t.Parallel()
	res := &resolver{src: policyCorpus()}
	st := &sink{}
	r := newRetriever(t, res, st)
	inst := corpusInstance()
	call := Call{
		Mandate:  shadway.Mandate{Version: 2},
		Bindings: []shadway.SourceBinding{{SourceInstanceID: inst.ID, CredentialRef: "cred_policy"}},
		Instance: inst, Scope: artifact.Scope{OrgID: "org_1", Mode: "test", MandateID: "mnd_1"},
		TaskID: "task_1", OperationID: "op_1",
	}

	_, rec, err := r.Search(context.Background(), call, source.SearchRequest{Query: "withdrawal"})
	if !errors.Is(err, ErrDenied) || rec.Allowed || rec.Reason != ReasonNoSource {
		t.Fatalf("err = %v, record = %+v; want ErrDenied no_source", err, rec)
	}
	_, frec, err := r.Fetch(context.Background(), call, source.Ref{SourceInstanceID: inst.ID, ExternalID: "pol_withdrawal"}, source.FetchOptions{})
	if !errors.Is(err, ErrDenied) || frec.Allowed || frec.Reason != ReasonNoSource {
		t.Fatalf("err = %v, record = %+v; want ErrDenied no_source", err, frec)
	}
	if len(res.refs) != 0 {
		t.Errorf("credentials resolved on denied requests: %v", res.refs)
	}
	if len(res.src.Searches())+len(res.src.Fetches()) != 0 {
		t.Error("adapter was called on denied requests")
	}
	if len(st.rows) != 0 {
		t.Error("artifact stored on a denied fetch")
	}
}

func TestRetrieverRecordsAdapterFailures(t *testing.T) {
	t.Parallel()
	res := &resolver{src: policyCorpus()}
	r := newRetriever(t, res, &sink{})
	inst := corpusInstance()
	call := Call{
		Mandate:  shadway.Mandate{Version: 1, Sources: []shadway.SourceGrant{{SourceInstanceID: inst.ID}}},
		Bindings: []shadway.SourceBinding{{SourceInstanceID: inst.ID}},
		Instance: inst, Scope: artifact.Scope{OrgID: "org_1", Mode: "test", MandateID: "mnd_1"},
		TaskID: "task_1", OperationID: "op_1",
	}
	_, rec, err := r.Fetch(context.Background(), call, source.Ref{SourceInstanceID: inst.ID, ExternalID: "nope"}, source.FetchOptions{})
	if !errors.Is(err, source.ErrNotFound) || rec.Error != "not_found" || !rec.Allowed {
		t.Errorf("err = %v, record = %+v; want not_found on an allowed fetch", err, rec)
	}
	_, rec, err = r.Search(context.Background(), call, source.SearchRequest{Query: "x", Filters: map[string]string{"bogus": "1"}})
	if !errors.Is(err, source.ErrUnsupportedFilter) || rec.Error != "unsupported_filter" {
		t.Errorf("err = %v, record = %+v; want unsupported_filter", err, rec)
	}

	// A granted instance the task has no binding for is a wiring bug.
	call.Bindings = nil
	_, rec, err = r.Search(context.Background(), call, source.SearchRequest{Query: "x"})
	if !errors.Is(err, ErrNoBinding) || rec.Error != "failed" {
		t.Errorf("err = %v, record = %+v; want ErrNoBinding", err, rec)
	}
}
