package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/source"
)

// SourceResolver builds the adapter for one instance under one credential,
// for retrievals stored in one artifact scope. It is called only after the
// gateway allowed the request, so a denied request never resolves a
// credential and never reaches vendor code.
type SourceResolver interface {
	Source(ctx context.Context, inst source.Instance, credentialRef string, scope artifact.Scope) (source.EvidenceSource, error)
}

// ArtifactSink stores a fetched object. The retriever streams the body in
// the same step that fetched it, so bytes never cross a step boundary.
type ArtifactSink interface {
	IngestArtifact(ctx context.Context, c artifact.Create, p artifact.Pending) (artifact.Artifact, error)
}

// Deps are the retriever's ports.
type Deps struct {
	Sources   SourceResolver
	Artifacts ArtifactSink
	Clock     shadway.Clock
	// NewArtifactID returns the deterministic id for the artifact one
	// operation fetches. The same operation id must always yield the same
	// artifact id so a replayed fetch dedupes instead of duplicating.
	NewArtifactID func(operationID string) string
	// MaxFetchBytes bounds a fetched body. Zero means DefaultMaxFetchBytes.
	MaxFetchBytes int64
}

// DefaultMaxFetchBytes is the fetch ceiling when Deps.MaxFetchBytes is zero.
const DefaultMaxFetchBytes = 100 << 20

// Retriever runs allowed searches and fetches against source adapters. It
// is used only inside durable steps: every call does I/O.
type Retriever struct {
	deps Deps
}

// New builds a retriever. Every port is required.
func New(deps Deps) (*Retriever, error) {
	switch {
	case deps.Sources == nil:
		return nil, errors.New("retrieval: source resolver is required")
	case deps.Artifacts == nil:
		return nil, errors.New("retrieval: artifact sink is required")
	case deps.Clock == nil:
		return nil, errors.New("retrieval: clock is required")
	case deps.NewArtifactID == nil:
		return nil, errors.New("retrieval: artifact id function is required")
	}
	if deps.MaxFetchBytes <= 0 {
		deps.MaxFetchBytes = DefaultMaxFetchBytes
	}
	return &Retriever{deps: deps}, nil
}

// Call is the task context one retrieval runs under: the signed authority,
// the credential wiring, the instance record the control plane holds, and
// the identity of the durable operation performing it.
type Call struct {
	Mandate  shadway.Mandate
	Bindings []shadway.SourceBinding
	Instance source.Instance
	// Scope is the artifact scope fetched objects are stored in.
	Scope       artifact.Scope
	TaskID      string
	OperationID string
	// Budget is the running retrieval tally the gateway's count and cost limits
	// are evaluated against. The resolver accumulates it across a wake and passes
	// a snapshot in; the zero value is a mandate that has retrieved nothing yet.
	Budget RetrievalState
}

// Errors the retriever returns alongside the ledger record.
var (
	// ErrDenied: the gateway refused the request. The record carries the
	// reason; no adapter was called and no credential was resolved.
	ErrDenied = errors.New("retrieval: denied")
	// ErrNoBinding: the mandate grants the instance but the task carries no
	// credential binding for it. That is a wiring bug, not a policy denial.
	ErrNoBinding = errors.New("retrieval: no source binding for instance")
)

// Search runs one search. The returned record is complete whether the
// request was allowed, denied, or failed, and the caller appends it to the
// ledger. Candidates are bounded and normalized: at most the requested
// limit, snippets and titles truncated, and every ref stamped with the
// instance that produced it.
func (r *Retriever) Search(ctx context.Context, c Call, req source.SearchRequest) (source.SearchResult, ledger.Retrieval, error) {
	rec := ledger.Retrieval{
		SourceInstanceID: c.Instance.ID,
		QueryDigest:      hexDigest(req.Query),
	}
	d := Evaluate(c.Mandate, c.Instance, Request{
		Kind: KindSearch, SourceInstanceID: c.Instance.ID, Scope: req.Scope, Now: r.deps.Clock.Now(),
	}, c.Budget)
	rec.Allowed, rec.Reason, rec.MandateVersion = d.Allow, d.Reason, d.MandateVersion
	if !d.Allow {
		return source.SearchResult{}, rec, fmt.Errorf("%w: %s", ErrDenied, d.Reason)
	}
	if utf8.RuneCountInString(req.Query) > source.MaxQueryRunes {
		rec.Allowed, rec.Reason = false, ReasonInvalidRequest
		return source.SearchResult{}, rec, fmt.Errorf("%w: query exceeds %d runes", ErrDenied, source.MaxQueryRunes)
	}
	adapter, err := r.resolve(ctx, c)
	if err != nil {
		rec.Error = "failed"
		return source.SearchResult{}, rec, err
	}
	searcher, ok := adapter.(source.Searcher)
	if !ok {
		rec.Error = "failed"
		return source.SearchResult{}, rec, errors.New("retrieval: adapter declares search but does not implement it")
	}
	req.Scope = d.EffectiveScope
	if req.Limit <= 0 || req.Limit > source.MaxCandidates {
		req.Limit = source.MaxCandidates
	}
	res, err := searcher.Search(ctx, req)
	if err != nil {
		rec.Error = classify(err)
		return source.SearchResult{}, rec, fmt.Errorf("retrieval: search %s: %w", c.Instance.ID, err)
	}
	res.Candidates = normalize(res.Candidates, c.Instance.ID, req.Limit)
	rec.CandidateCount = len(res.Candidates)
	rec.Truncated = res.Truncated
	rec.CostNanoUSD = res.CostNanoUSD
	rec.CandidateRefHashes = make([]string, 0, len(res.Candidates))
	for _, cand := range res.Candidates {
		rec.CandidateRefHashes = append(rec.CandidateRefHashes, refHash(cand.Ref))
	}
	return res, rec, nil
}

// Fetch runs one fetch and stores what comes back. A ref is a name, never a
// right: the gateway is evaluated again here, and the adapter runs under the
// delegated principal so the source's own permissions are checked at fetch
// time.
func (r *Retriever) Fetch(ctx context.Context, c Call, ref source.Ref, opts source.FetchOptions) (artifact.Artifact, ledger.Retrieval, error) {
	rec := ledger.Retrieval{
		SourceInstanceID: c.Instance.ID,
		RefHash:          refHash(ref),
	}
	now := r.deps.Clock.Now()
	d := Evaluate(c.Mandate, c.Instance, Request{
		Kind: KindFetch, SourceInstanceID: ref.SourceInstanceID, Now: now,
	}, c.Budget)
	rec.Allowed, rec.Reason, rec.MandateVersion = d.Allow, d.Reason, d.MandateVersion
	if !d.Allow {
		return artifact.Artifact{}, rec, fmt.Errorf("%w: %s", ErrDenied, d.Reason)
	}
	if ref.ExternalID == "" {
		rec.Allowed, rec.Reason = false, ReasonInvalidRequest
		return artifact.Artifact{}, rec, fmt.Errorf("%w: ref has no external id", ErrDenied)
	}
	adapter, err := r.resolve(ctx, c)
	if err != nil {
		rec.Error = "failed"
		return artifact.Artifact{}, rec, err
	}
	if opts.MaxBytes <= 0 || opts.MaxBytes > r.deps.MaxFetchBytes {
		opts.MaxBytes = r.deps.MaxFetchBytes
	}
	fetched, err := adapter.Fetch(ctx, ref, opts)
	if err != nil {
		rec.Error = classify(err)
		return artifact.Artifact{}, rec, fmt.Errorf("retrieval: fetch %s: %w", c.Instance.ID, err)
	}
	rec.CostNanoUSD = fetched.CostNanoUSD
	if fetched.Pending == nil {
		if fetched.ExistingArtifactID == "" {
			rec.Error = "failed"
			return artifact.Artifact{}, rec, fmt.Errorf("retrieval: adapter %s returned neither an artifact nor a pending object", c.Instance.ID)
		}
		rec.ArtifactID = fetched.ExistingArtifactID
		return artifact.Artifact{ID: fetched.ExistingArtifactID}, rec, nil
	}
	if fetched.ExistingArtifactID != "" {
		rec.Error = "failed"
		return artifact.Artifact{}, rec, fmt.Errorf("retrieval: adapter %s returned both an artifact and a pending object", c.Instance.ID)
	}

	p := *fetched.Pending
	// The adapter names the object; the runtime names the instance and the
	// retrieval time. An adapter cannot attribute an object to another
	// instance or backdate it.
	p.Source.SourceInstanceID = c.Instance.ID
	p.Source.RetrievedAt = now
	if p.Source.ExternalID == "" {
		p.Source.ExternalID = ref.ExternalID
	}
	if p.Source.Version == "" {
		p.Source.Version = ref.Version
	}
	if err := p.Validate(); err != nil {
		rec.Error = "failed"
		return artifact.Artifact{}, rec, fmt.Errorf("retrieval: adapter %s returned an invalid object: %w", c.Instance.ID, err)
	}
	a, err := r.deps.Artifacts.IngestArtifact(ctx, artifact.Create{
		ID:          r.deps.NewArtifactID(c.OperationID),
		Scope:       c.Scope,
		TaskID:      c.TaskID,
		Kind:        p.Kind,
		MediaType:   p.MediaType,
		Filename:    p.Filename,
		Source:      p.Source,
		OperationID: c.OperationID,
	}, p)
	if err != nil {
		rec.Error = classify(err)
		return artifact.Artifact{}, rec, fmt.Errorf("retrieval: store fetched object: %w", err)
	}
	rec.ArtifactID, rec.SHA256 = a.ID, a.SHA256
	return a, rec, nil
}

func (r *Retriever) resolve(ctx context.Context, c Call) (source.EvidenceSource, error) {
	var credentialRef string
	found := false
	for _, b := range c.Bindings {
		if b.SourceInstanceID == c.Instance.ID {
			credentialRef, found = b.CredentialRef, true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrNoBinding, c.Instance.ID)
	}
	adapter, err := r.deps.Sources.Source(ctx, c.Instance, credentialRef, c.Scope)
	if err != nil {
		return nil, fmt.Errorf("retrieval: resolve source %s: %w", c.Instance.ID, err)
	}
	return adapter, nil
}

// normalize bounds a search result and stamps every candidate with the
// instance the request ran against.
func normalize(cands []source.Candidate, instanceID string, limit int) []source.Candidate {
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]source.Candidate, 0, len(cands))
	for _, c := range cands {
		c.Ref.SourceInstanceID = instanceID
		c.Title = truncateRunes(c.Title, source.MaxCandidateTitles)
		c.Snippet = truncateRunes(c.Snippet, source.MaxSnippetRunes)
		out = append(out, c)
	}
	return out
}

// classify maps an adapter or store error to the ledger's error class.
func classify(err error) string {
	switch {
	case errors.Is(err, source.ErrNotFound):
		return "not_found"
	case errors.Is(err, source.ErrTooLarge), errors.Is(err, artifact.ErrTooLarge):
		return "too_large"
	case errors.Is(err, source.ErrUnsupportedFilter):
		return "unsupported_filter"
	case errors.Is(err, source.ErrScope):
		return "scope"
	}
	return "failed"
}

func refHash(ref source.Ref) string {
	return hexDigest(ref.SourceInstanceID + "|" + ref.ExternalID + "|" + ref.Version)
}

func hexDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
