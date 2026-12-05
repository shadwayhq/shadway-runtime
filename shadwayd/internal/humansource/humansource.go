// Package humansource is the evidence source behind uploads. A person's
// uploads are already artifacts, so search runs over artifact metadata and
// extracted text, and fetch names the existing artifact instead of
// producing bytes.
package humansource

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Source is one organization's upload source, bound to the mandate whose
// uploads it exposes. Uploads belong to a mandate, so a source is built per
// retrieval call rather than per organization.
type Source struct {
	db         *storage.Store
	instanceID string
	orgID      string
	mode       string
	mandateID  string
}

var (
	_ source.EvidenceSource = (*Source)(nil)
	_ source.Searcher       = (*Source)(nil)
)

// New builds the upload source for one mandate.
func New(db *storage.Store, instanceID, orgID, mode, mandateID string) *Source {
	return &Source{db: db, instanceID: instanceID, orgID: orgID, mode: mode, mandateID: mandateID}
}

// Descriptor implements source.EvidenceSource.
func (s *Source) Descriptor() source.Descriptor { return sourcecatalog.HumanDescriptor() }

// Search matches the query against filenames and extracted text. Uploads
// have no scope keys, so any include narrows to nothing and any exclude
// removes nothing. It defines no filters.
func (s *Source) Search(ctx context.Context, req source.SearchRequest) (source.SearchResult, error) {
	if len(req.Filters) > 0 {
		return source.SearchResult{}, source.ErrUnsupportedFilter
	}
	if len(req.Scope.Include) > 0 {
		return source.SearchResult{}, nil
	}
	limit := req.Limit
	if limit <= 0 || limit > source.MaxCandidates {
		limit = source.MaxCandidates
	}
	rows, err := s.db.SearchSourceArtifacts(ctx, s.orgID, s.mode, s.mandateID, s.instanceID, req.Query, int32(limit+1))
	if err != nil {
		return source.SearchResult{}, err
	}
	res := source.SearchResult{}
	if len(rows) > limit {
		rows = rows[:limit]
		res.Truncated = true
	}
	for _, a := range rows {
		if req.After != nil && !a.CreatedAt.After(*req.After) {
			continue
		}
		if req.Before != nil && !a.CreatedAt.Before(*req.Before) {
			continue
		}
		created := a.CreatedAt
		res.Candidates = append(res.Candidates, source.Candidate{
			Ref:       source.Ref{SourceInstanceID: s.instanceID, ExternalID: a.ID},
			Title:     a.Filename,
			Snippet:   snippet(a.Filename),
			Kind:      a.Kind,
			CreatedAt: &created,
			Security:  a.Source.Security,
		})
	}
	return res, nil
}

// Fetch resolves the ref to the existing artifact. The artifact must belong
// to this mandate and this source; anything else is not found.
func (s *Source) Fetch(ctx context.Context, ref source.Ref, _ source.FetchOptions) (source.Fetched, error) {
	a, err := s.db.GetArtifactInMandate(ctx, ref.ExternalID, s.orgID, s.mode, s.mandateID)
	if errors.Is(err, storage.ErrNotFound) {
		return source.Fetched{}, source.ErrNotFound
	}
	if err != nil {
		return source.Fetched{}, fmt.Errorf("humansource: fetch %s: %w", ref.ExternalID, err)
	}
	if a.Source.SourceInstanceID != s.instanceID {
		return source.Fetched{}, source.ErrNotFound
	}
	return source.Fetched{Ref: ref, ExistingArtifactID: a.ID}, nil
}

func snippet(text string) string {
	if utf8.RuneCountInString(text) <= source.MaxSnippetRunes {
		return text
	}
	return string([]rune(text)[:source.MaxSnippetRunes])
}
