// Package exa is the public-web evidence source backed by the Exa search API.
// It is the resolver's window onto the open web: Search stages page candidates
// and Fetch turns a chosen URL into a stored web_page artifact. It is
// stdlib-only, so it lives in the core module beside the in-memory fake rather
// than in its own vendor module.
//
// A public-web source has one scope dimension, the host: Scope.Include["domain"]
// restricts results to the listed hosts and Scope.Exclude["domain"] removes
// them, mapping onto Exa's includeDomains/excludeDomains. It declares no other
// scope key; a scope it cannot express is refused rather than silently widened.
package exa

import (
	"context"
	"net/http"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
)

// scopeKeyDomain is the one scope dimension a public-web source enforces.
const scopeKeyDomain = "domain"

// snippetChars is the text length asked of Exa per search hit. It is generous
// enough to preview a result and is clipped to source.MaxSnippetRunes before it
// leaves the adapter.
const snippetChars = 1200

// Config configures the source. APIKey is the deployment's Exa key —
// construction-time material that never rides in a task, a candidate, or an
// error.
type Config struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
}

// Source implements source.EvidenceSource and source.Searcher over Exa.
type Source struct {
	client *client
	desc   source.Descriptor
}

var (
	_ source.EvidenceSource = (*Source)(nil)
	_ source.Searcher       = (*Source)(nil)
)

// New builds a source. An empty API key is a wiring error.
func New(cfg Config) (*Source, error) {
	c, err := newClient(cfg.APIKey, cfg.BaseURL, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	return &Source{
		client: c,
		desc: source.Descriptor{
			Kind:        source.KindPublicWeb,
			Domains:     []source.InformationDomain{source.DomainPublic, source.DomainPolicy, source.DomainRegulation},
			ObjectKinds: []artifact.Kind{artifact.KindWebPage},
			Modes:       source.Modes{Search: true},
			Freshness:   source.FreshnessIndexed,
			// The web yields general pages by default; a page on a domain the
			// deployment has verified as an authority classifies higher at
			// citation time. Listing those classes here keeps a policy or
			// regulation need routable to the public web instead of excluding it.
			PossibleSourceClasses: []epistemic.SourceClass{
				epistemic.SourceGeneralWeb, epistemic.SourceSecondary,
				epistemic.SourceGovernmentAuthority, epistemic.SourceInstitutionPolicy,
			},
			AuthenticityFloor: epistemic.AuthenticityUnverified,
		},
	}, nil
}

// Descriptor implements source.EvidenceSource.
func (s *Source) Descriptor() source.Descriptor { return s.desc }

// Search runs one Exa search inside the request scope. It defines one filter,
// "category" (Exa's result category); any other filter is refused so a caller
// never believes a constraint was applied that was not.
func (s *Source) Search(ctx context.Context, req source.SearchRequest) (source.SearchResult, error) {
	category := ""
	for k, v := range req.Filters {
		if k != "category" {
			return source.SearchResult{}, source.ErrUnsupportedFilter
		}
		category = v
	}
	include, exclude, err := domainsOf(req.Scope)
	if err != nil {
		return source.SearchResult{}, err
	}
	limit := req.Limit
	if limit <= 0 || limit > source.MaxCandidates {
		limit = source.MaxCandidates
	}

	res, err := s.client.search(ctx, searchParams{
		Query:          req.Query,
		NumResults:     limit,
		Category:       category,
		TextMaxChars:   snippetChars,
		IncludeDomains: include,
		ExcludeDomains: exclude,
	})
	if err != nil {
		return source.SearchResult{}, err
	}

	out := source.SearchResult{CostNanoUSD: res.CostNanoUSD}
	if len(res.Hits) > limit {
		res.Hits = res.Hits[:limit]
		out.Truncated = true
	}
	for _, h := range res.Hits {
		u := h.canonicalURL()
		if u == "" {
			continue
		}
		out.Candidates = append(out.Candidates, source.Candidate{
			Ref:      source.Ref{ExternalID: u},
			Title:    h.Title,
			Snippet:  clipRunes(h.Text, source.MaxSnippetRunes),
			Kind:     artifact.KindWebPage,
			URI:      u,
			Security: artifact.SourceSecurity{Classification: artifact.ClassificationPublic},
		})
	}
	return out, nil
}

// Fetch reads the full text of the ref's URL as a web_page artifact. A URL Exa
// could not retrieve is source.ErrNotFound: possession of a candidate is never
// a guarantee the page still resolves.
func (s *Source) Fetch(ctx context.Context, ref source.Ref, opts source.FetchOptions) (source.Fetched, error) {
	if ref.ExternalID == "" {
		return source.Fetched{}, source.ErrNotFound
	}
	maxChars := 0
	if opts.MaxBytes > 0 {
		maxChars = int(opts.MaxBytes)
	}
	res, err := s.client.contents(ctx, ref.ExternalID, maxChars)
	if err != nil {
		return source.Fetched{}, err
	}
	if !res.OK {
		return source.Fetched{}, source.ErrNotFound
	}
	text := res.Doc.Text
	if opts.MaxBytes > 0 && int64(len(text)) > opts.MaxBytes {
		return source.Fetched{}, source.ErrTooLarge
	}

	p := &artifact.Pending{
		Kind:      artifact.KindWebPage,
		MediaType: "text/plain; charset=utf-8",
		Filename:  res.Doc.Title,
		Source: artifact.Source{
			SourceInstanceID: ref.SourceInstanceID,
			ExternalID:       ref.ExternalID,
			URI:              ref.ExternalID,
			Security:         artifact.SourceSecurity{Classification: artifact.ClassificationPublic},
		},
		Content: artifact.FromBytes([]byte(text)),
	}
	if opts.WantText {
		p.Text = text
	}
	return source.Fetched{Ref: ref, Pending: p, CostNanoUSD: res.CostNanoUSD}, nil
}

// domainsOf reads the host include/exclude lists from a scope and refuses any
// other scope key: a public-web source narrows by host and nothing else, and a
// scope it cannot honor must fail closed rather than run unnarrowed.
func domainsOf(sc source.Scope) (include, exclude []string, err error) {
	for k, v := range sc.Include {
		if k != scopeKeyDomain {
			return nil, nil, source.ErrScope
		}
		include = v
	}
	for k, v := range sc.Exclude {
		if k != scopeKeyDomain {
			return nil, nil, source.ErrScope
		}
		exclude = v
	}
	return include, exclude, nil
}

func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
