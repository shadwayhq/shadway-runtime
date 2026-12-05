// Package memsource is an in-memory evidence source. Tests use it as a fake
// adapter, and the UIC scenario uses it as an internal policy corpus, which
// proves the resolver never depends on which adapter is behind an instance.
package memsource

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/source"
)

// Object is one searchable, fetchable document.
type Object struct {
	ExternalID string
	Version    string
	Title      string
	Text       string
	Kind       artifact.Kind
	MediaType  string
	Filename   string
	URI        string
	CreatedAt  time.Time
	// Attrs are the scope attributes a Scope's include/exclude keys match
	// against: {"labels": "UIC", "folder": "policies"}.
	Attrs    map[string]string
	Security artifact.SourceSecurity
	// ExistingArtifactID, when set, makes Fetch return that artifact instead
	// of the text, the way an upload source does.
	ExistingArtifactID string
}

// Source is the in-memory adapter. It is safe for concurrent use.
type Source struct {
	desc source.Descriptor
	// SearchCostNanoUSD and FetchCostNanoUSD are charged per call.
	SearchCostNanoUSD int64
	FetchCostNanoUSD  int64

	mu       sync.Mutex
	objects  []Object
	searches []source.SearchRequest
	fetches  []source.Ref
}

var (
	_ source.EvidenceSource = (*Source)(nil)
	_ source.Searcher       = (*Source)(nil)
)

// New builds a source with the given descriptor and objects. Search is
// always declared.
func New(desc source.Descriptor, objects ...Object) *Source {
	desc.Modes.Search = true
	return &Source{desc: desc, objects: slices.Clone(objects)}
}

// Descriptor implements source.EvidenceSource.
func (s *Source) Descriptor() source.Descriptor { return s.desc }

// Add appends objects.
func (s *Source) Add(objects ...Object) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects = append(s.objects, objects...)
}

// Searches returns every search request received, in order.
func (s *Source) Searches() []source.SearchRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.searches)
}

// Fetches returns every ref fetched, in order.
func (s *Source) Fetches() []source.Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.fetches)
}

// Search matches every query term against title and text, case-insensitive,
// inside the request scope. It orders hits by external id so results are
// deterministic. The only filter it defines is "kind".
func (s *Source) Search(ctx context.Context, req source.SearchRequest) (source.SearchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.searches = append(s.searches, req)
	for k := range req.Filters {
		if k != "kind" {
			return source.SearchResult{}, source.ErrUnsupportedFilter
		}
	}
	terms := strings.Fields(strings.ToLower(req.Query))
	var hits []Object
	for _, o := range s.objects {
		if !inScope(o, req.Scope) {
			continue
		}
		if want := req.Filters["kind"]; want != "" && string(o.Kind) != want {
			continue
		}
		if req.After != nil && !o.CreatedAt.After(*req.After) {
			continue
		}
		if req.Before != nil && !o.CreatedAt.Before(*req.Before) {
			continue
		}
		hay := strings.ToLower(o.Title + " " + o.Text)
		matched := true
		for _, t := range terms {
			if !strings.Contains(hay, t) {
				matched = false
				break
			}
		}
		if matched {
			hits = append(hits, o)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].ExternalID < hits[j].ExternalID })
	limit := req.Limit
	if limit <= 0 || limit > source.MaxCandidates {
		limit = source.MaxCandidates
	}
	res := source.SearchResult{CostNanoUSD: s.SearchCostNanoUSD}
	if len(hits) > limit {
		hits = hits[:limit]
		res.Truncated = true
	}
	for _, o := range hits {
		created := o.CreatedAt
		res.Candidates = append(res.Candidates, source.Candidate{
			Ref:       source.Ref{ExternalID: o.ExternalID, Version: o.Version},
			Title:     o.Title,
			Snippet:   snippet(o.Text),
			Kind:      o.Kind,
			CreatedAt: &created,
			URI:       o.URI,
			Security:  o.Security,
		})
	}
	return res, nil
}

// Fetch returns the object's text as a pending artifact.
func (s *Source) Fetch(ctx context.Context, ref source.Ref, opts source.FetchOptions) (source.Fetched, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetches = append(s.fetches, ref)
	for _, o := range s.objects {
		if o.ExternalID != ref.ExternalID || (ref.Version != "" && o.Version != ref.Version) {
			continue
		}
		if o.ExistingArtifactID != "" {
			return source.Fetched{Ref: ref, ExistingArtifactID: o.ExistingArtifactID, CostNanoUSD: s.FetchCostNanoUSD}, nil
		}
		if opts.MaxBytes > 0 && int64(len(o.Text)) > opts.MaxBytes {
			return source.Fetched{}, source.ErrTooLarge
		}
		mediaType := o.MediaType
		if mediaType == "" {
			mediaType = "text/plain; charset=utf-8"
		}
		kind := o.Kind
		if kind == "" {
			kind = artifact.KindDocument
		}
		p := &artifact.Pending{
			Kind:      kind,
			MediaType: mediaType,
			Filename:  o.Filename,
			Source: artifact.Source{
				SourceInstanceID: ref.SourceInstanceID,
				ExternalID:       o.ExternalID,
				Version:          o.Version,
				URI:              o.URI,
				Security:         o.Security,
			},
			Content: artifact.FromBytes([]byte(o.Text)),
		}
		if opts.WantText {
			p.Text = o.Text
		}
		return source.Fetched{Ref: ref, Pending: p, CostNanoUSD: s.FetchCostNanoUSD}, nil
	}
	return source.Fetched{}, source.ErrNotFound
}

// inScope applies include and exclude attributes. An object with no value
// for an included key is outside that include.
func inScope(o Object, sc source.Scope) bool {
	for key, allowed := range sc.Include {
		v, ok := o.Attrs[key]
		if !ok || !slices.Contains(allowed, v) {
			return false
		}
	}
	for key, denied := range sc.Exclude {
		if v, ok := o.Attrs[key]; ok && slices.Contains(denied, v) {
			return false
		}
	}
	return true
}

func snippet(text string) string {
	if utf8.RuneCountInString(text) <= source.MaxSnippetRunes {
		return text
	}
	return string([]rune(text)[:source.MaxSnippetRunes])
}
