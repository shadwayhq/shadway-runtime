// Package sourcetest is the conformance suite every evidence source adapter
// runs. It checks the contract the retriever relies on: a valid descriptor,
// bounded candidates that carry no bytes, scope enforced in search, refs
// that fetch the same bytes twice, and the shared error values for missing
// objects and unknown filters.
package sourcetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/source"
)

// Harness is what an adapter's test supplies.
type Harness struct {
	Source source.EvidenceSource
	// Query and Scope are a search the adapter answers with at least one
	// candidate; every hit must be inside Scope.
	Query string
	Scope source.Scope
	// NarrowScope is a scope under which the same query returns strictly
	// fewer candidates than Scope, or none. It proves the adapter enforces
	// scope in the query rather than ignoring it.
	NarrowScope source.Scope
	// MissingRef is a ref the adapter must answer with source.ErrNotFound.
	MissingRef source.Ref
}

// Run executes the suite.
func Run(t *testing.T, h Harness) {
	t.Helper()
	ctx := context.Background()

	t.Run("descriptor is valid", func(t *testing.T) {
		if err := h.Source.Descriptor().Validate(); err != nil {
			t.Fatalf("Descriptor: %v", err)
		}
	})

	searcher, ok := h.Source.(source.Searcher)
	if h.Source.Descriptor().Modes.Search != ok {
		t.Fatalf("descriptor declares search=%v but adapter implements Searcher=%v", h.Source.Descriptor().Modes.Search, ok)
	}
	if !ok {
		return
	}

	var first source.Candidate
	t.Run("search is bounded and carries no bytes", func(t *testing.T) {
		res, err := searcher.Search(ctx, source.SearchRequest{Query: h.Query, Scope: h.Scope, Limit: 1})
		if err != nil {
			t.Fatalf("Search: %v", err)
		}
		if len(res.Candidates) != 1 {
			t.Fatalf("got %d candidates with limit 1, want exactly 1", len(res.Candidates))
		}
		first = res.Candidates[0]
		if first.Ref.ExternalID == "" {
			t.Error("candidate has no external id")
		}
		if utf8.RuneCountInString(first.Snippet) > source.MaxSnippetRunes {
			t.Errorf("snippet is %d runes, over %d", utf8.RuneCountInString(first.Snippet), source.MaxSnippetRunes)
		}
		if !first.Kind.Valid() {
			t.Errorf("candidate kind %q is not valid", first.Kind)
		}
	})

	t.Run("search enforces scope", func(t *testing.T) {
		wide, err := searcher.Search(ctx, source.SearchRequest{Query: h.Query, Scope: h.Scope})
		if err != nil {
			t.Fatalf("Search wide: %v", err)
		}
		narrow, err := searcher.Search(ctx, source.SearchRequest{Query: h.Query, Scope: h.NarrowScope})
		if err != nil {
			t.Fatalf("Search narrow: %v", err)
		}
		if len(narrow.Candidates) >= len(wide.Candidates) {
			t.Errorf("narrow scope returned %d candidates, wide returned %d; scope is not enforced", len(narrow.Candidates), len(wide.Candidates))
		}
	})

	t.Run("unknown filter is rejected", func(t *testing.T) {
		_, err := searcher.Search(ctx, source.SearchRequest{
			Query: h.Query, Scope: h.Scope, Filters: map[string]string{"sourcetest_unknown_filter": "x"},
		})
		if !errors.Is(err, source.ErrUnsupportedFilter) {
			t.Errorf("err = %v, want ErrUnsupportedFilter", err)
		}
	})

	t.Run("fetch is deterministic and attributed", func(t *testing.T) {
		if first.Ref.ExternalID == "" {
			t.Skip("no candidate to fetch")
		}
		ref := first.Ref
		ref.SourceInstanceID = "src_sourcetest"
		a := fetchSum(t, h.Source, ref)
		b := fetchSum(t, h.Source, ref)
		if a != b {
			t.Errorf("two fetches of %+v hashed differently", ref)
		}
	})

	t.Run("missing ref is not found", func(t *testing.T) {
		_, err := h.Source.Fetch(ctx, h.MissingRef, source.FetchOptions{})
		if !errors.Is(err, source.ErrNotFound) {
			t.Errorf("err = %v, want ErrNotFound", err)
		}
	})
}

// fetchSum fetches a ref and returns the content hash, or the existing
// artifact id for sources whose objects are already artifacts.
func fetchSum(t *testing.T, s source.EvidenceSource, ref source.Ref) string {
	t.Helper()
	f, err := s.Fetch(context.Background(), ref, source.FetchOptions{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if err := f.Validate(); err != nil {
		t.Fatalf("Fetched: %v", err)
	}
	if f.ExistingArtifactID != "" {
		return f.ExistingArtifactID
	}
	if f.Pending.Source.SourceInstanceID != ref.SourceInstanceID {
		t.Errorf("pending source instance = %q, want the fetched ref's %q", f.Pending.Source.SourceInstanceID, ref.SourceInstanceID)
	}
	if f.Pending.Source.ExternalID != ref.ExternalID {
		t.Errorf("pending external id = %q, want %q", f.Pending.Source.ExternalID, ref.ExternalID)
	}
	rc, err := f.Pending.Content.Open()
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(h.Sum(nil))
}
