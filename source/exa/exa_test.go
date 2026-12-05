package exa_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/exa"
	"github.com/shadwayhq/shadway-runtime/source/sourcetest"
)

// page is one document the fake Exa backend holds.
type page struct {
	url, title, text string
}

func (p page) host() string {
	u, err := url.Parse(p.url)
	if err != nil {
		return ""
	}
	return u.Host
}

var corpus = []page{
	{"https://example.gov/policy", "NSF Policy", "federal withdrawal policy for grant recipients"},
	{"https://example.edu/policy", "Example University Policy", "university withdrawal policy and refund schedule"},
	{"https://forum.example/thread", "Forum thread", "a discussion about withdrawal policy on campus"},
}

// fakeExa is an httptest backend implementing the two endpoints the adapter
// calls. Search honors includeDomains/excludeDomains so scope enforcement is
// observable; contents returns success for a known url and a failed status for
// an unknown one.
func fakeExa(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query          string   `json:"query"`
			NumResults     int      `json:"numResults"`
			IncludeDomains []string `json:"includeDomains"`
			ExcludeDomains []string `json:"excludeDomains"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		terms := strings.Fields(strings.ToLower(body.Query))
		var results []map[string]any
		for _, p := range corpus {
			if len(body.IncludeDomains) > 0 && !contains(body.IncludeDomains, p.host()) {
				continue
			}
			if contains(body.ExcludeDomains, p.host()) {
				continue
			}
			hay := strings.ToLower(p.title + " " + p.text)
			if !allIn(terms, hay) {
				continue
			}
			results = append(results, map[string]any{"url": p.url, "title": p.title, "text": p.text})
			if body.NumResults > 0 && len(results) >= body.NumResults {
				break
			}
		}
		writeJSON(w, map[string]any{"results": results, "costDollars": map[string]any{"total": "0.005"}})
	})
	mux.HandleFunc("/contents", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URLs []string `json:"urls"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		want := ""
		if len(body.URLs) > 0 {
			want = body.URLs[0]
		}
		for _, p := range corpus {
			if p.url == want {
				writeJSON(w, map[string]any{
					"results":     []map[string]any{{"url": p.url, "title": p.title, "text": p.text}},
					"statuses":    []map[string]any{{"id": p.url, "status": "success"}},
					"costDollars": map[string]any{"total": "0.001"},
				})
				return
			}
		}
		writeJSON(w, map[string]any{
			"results":     []map[string]any{},
			"statuses":    []map[string]any{{"id": want, "status": "error"}},
			"costDollars": map[string]any{"total": "0"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newSource(t *testing.T) *exa.Source {
	t.Helper()
	srv := fakeExa(t)
	s, err := exa.New(exa.Config{APIKey: "test-key", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("new source: %v", err)
	}
	return s
}

// TestConformance runs the shared source adapter suite. NarrowScope restricts to
// example.gov, which returns strictly fewer hits for "policy" than the whole web.
func TestConformance(t *testing.T) {
	sourcetest.Run(t, sourcetest.Harness{
		Source:      newSource(t),
		Query:       "withdrawal policy",
		Scope:       source.Scope{},
		NarrowScope: source.Scope{Include: map[string][]string{"domain": {"example.gov"}}},
		MissingRef:  source.Ref{SourceInstanceID: "src_public_web_org1", ExternalID: "https://missing.example/gone"},
	})
}

// TestFetchReadsPageText proves a fetch turns a URL into a public web_page
// artifact carrying the page text and meters the vendor cost.
func TestFetchReadsPageText(t *testing.T) {
	s := newSource(t)
	ref := source.Ref{SourceInstanceID: "src_public_web_org1", ExternalID: "https://example.edu/policy"}

	got, err := s.Fetch(context.Background(), ref, source.FetchOptions{WantText: true})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.Pending == nil {
		t.Fatal("fetch returned no pending artifact")
	}
	if got.Pending.Kind != "web_page" {
		t.Errorf("kind = %q, want web_page", got.Pending.Kind)
	}
	if got.Pending.Source.Security.Classification != "public" {
		t.Errorf("classification = %q, want public", got.Pending.Source.Security.Classification)
	}
	if !strings.Contains(got.Pending.Text, "refund schedule") {
		t.Errorf("page text missing: %q", got.Pending.Text)
	}
	if got.CostNanoUSD != 1_000_000 {
		t.Errorf("cost = %d nano, want 1000000 ($0.001)", got.CostNanoUSD)
	}
}

// TestUnexpressibleScopeIsRefused proves a scope key the source cannot honor
// fails closed rather than running unnarrowed.
func TestUnexpressibleScopeIsRefused(t *testing.T) {
	s := newSource(t)
	_, err := s.Search(context.Background(), source.SearchRequest{
		Query: "policy", Scope: source.Scope{Include: map[string][]string{"label": {"Example University"}}},
	})
	if err != source.ErrScope {
		t.Errorf("err = %v, want ErrScope", err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

func allIn(terms []string, hay string) bool {
	for _, t := range terms {
		if !strings.Contains(hay, t) {
			return false
		}
	}
	return true
}
