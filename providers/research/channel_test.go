package research_test

import (
	"context"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/providers/research"
	"github.com/shadwayhq/shadway-runtime/providers/research/internal/exa/exatest"
)

// newChannel builds a descriptor over the fake Exa backend and returns its
// channel for direct execution.
func newChannel(t *testing.T, srv *exatest.Server) shadway.Channel {
	t.Helper()
	p, err := research.New(research.Config{APIKey: exatest.APIKey, BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	return p.Descriptor().Channel
}

func exec(name string, params map[string]any) shadway.Execution {
	return shadway.Execution{
		Action:      shadway.Action{Name: name, Params: params},
		Credentials: shadway.Credentials{Ref: "public_web|org_1"},
	}
}

func TestSearchClipsSnippetAndReportsCost(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	longText := strings.Repeat("a", 2000)
	srv.Respond("/search", map[string]any{
		"results": []any{map[string]any{
			"url": "https://example.com/a", "title": "A", "author": "Ann",
			"publishedDate": "2024-01-01", "text": longText,
		}},
		"costDollars": map[string]any{"total": 0.005},
	})

	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionSearch, map[string]any{
		"query": "anything",
	}))
	if err != nil || !res.OK {
		t.Fatalf("search failed: %+v %v", res, err)
	}
	results, _ := res.Output["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("want 1 result, got %d", len(results))
	}
	snippet, _ := results[0].(map[string]any)["snippet"].(string)
	if runes := len([]rune(snippet)); runes > 600 {
		t.Errorf("snippet not clipped: %d runes", runes)
	}
	if res.CostNanoUSD == nil || *res.CostNanoUSD != 5_000_000 {
		t.Errorf("cost = %v, want 5000000 nano", res.CostNanoUSD)
	}
	// Search output must be labelled untrusted: a page is never an instruction.
	if lbl := res.OutputLabels["results"]; lbl.Integrity != shadway.IntegrityUntrusted {
		t.Errorf("results label integrity = %v, want untrusted", lbl.Integrity)
	}
}

func TestSearchTruncatesToRequestedCount(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	// The backend over-returns; the channel must honor num_results and flag it.
	srv.Respond("/search", map[string]any{
		"results": []any{
			map[string]any{"url": "https://e.com/1", "title": "1"},
			map[string]any{"url": "https://e.com/2", "title": "2"},
			map[string]any{"url": "https://e.com/3", "title": "3"},
		},
	})
	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionSearch, map[string]any{
		"query": "x", "num_results": float64(2),
	}))
	if err != nil || !res.OK {
		t.Fatalf("search failed: %+v %v", res, err)
	}
	if got := len(res.Output["results"].([]any)); got != 2 {
		t.Errorf("want 2 results after truncation, got %d", got)
	}
	if truncated, _ := res.Output["truncated"].(bool); !truncated {
		t.Error("want truncated=true")
	}
}

func TestDeepSearchUsesDistinctProviderModeAndProof(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	srv.Respond("/search", map[string]any{
		"results":     []any{map[string]any{"url": "https://example.com/deep", "title": "Deep"}},
		"costDollars": map[string]any{"total": 0.012},
	})
	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionDeepSearch, map[string]any{
		"query": "complex topic", "num_results": 10,
	}))
	if err != nil || !res.OK || res.Proof != "research://deep_search" {
		t.Fatalf("deep search result=%+v err=%v", res, err)
	}
	if res.CostNanoUSD == nil || *res.CostNanoUSD != 12_000_000 {
		t.Fatalf("deep search cost=%v", res.CostNanoUSD)
	}
	dispatches := srv.Dispatches()
	if len(dispatches) != 1 || dispatches[0].Path != "/search" || dispatches[0].Body["type"] != "deep" || dispatches[0].Body["numResults"] != float64(10) {
		t.Fatalf("deep search dispatches=%+v", dispatches)
	}
	if _, ok := dispatches[0].Body["additionalQueries"]; ok {
		t.Fatal("unpriced query expansion sent to provider")
	}
	if _, ok := dispatches[0].Body["summary"]; ok {
		t.Fatal("paid summary sent to provider")
	}
}

func TestReadProducesArtifactsAndPerURLStatuses(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	// One URL reads, one fails at the backend, one is neither returned nor
	// reported (a silent miss). The channel must produce one artifact and three
	// statuses in request order.
	srv.Respond("/contents", map[string]any{
		"results": []any{map[string]any{
			"url": "https://ok.com", "title": "OK", "text": "the page body",
		}},
		"statuses": []any{
			map[string]any{"id": "https://ok.com", "status": "success"},
			map[string]any{"id": "https://fail.com", "status": "error", "error": map[string]any{"tag": "CRAWL_NOT_FOUND"}},
		},
		"costDollars": map[string]any{"total": 0.01},
	})

	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionRead, map[string]any{
		"urls": []string{"https://ok.com", "https://fail.com", "https://silent.com"},
	}))
	if err != nil || !res.OK {
		t.Fatalf("read failed: %+v %v", res, err)
	}
	if len(res.Artifacts) != 1 {
		t.Fatalf("want 1 artifact, got %d", len(res.Artifacts))
	}
	got := res.Artifacts[0]
	if got.Kind != artifact.KindWebPage {
		t.Errorf("kind = %q, want web_page", got.Kind)
	}
	if got.Source.Security.Classification != artifact.ClassificationPublic {
		t.Errorf("classification = %q, want public", got.Source.Security.Classification)
	}
	if got.Source.ExternalID != "https://ok.com" || got.Text != "the page body" {
		t.Errorf("artifact source/text wrong: %+v", got.Source)
	}
	statuses, _ := res.Output["statuses"].([]any)
	if len(statuses) != 3 {
		t.Fatalf("want 3 statuses, got %d", len(statuses))
	}
	want := []struct {
		url string
		ok  bool
	}{{"https://ok.com", true}, {"https://fail.com", false}, {"https://silent.com", false}}
	for i, w := range want {
		s := statuses[i].(map[string]any)
		if s["url"] != w.url || s["ok"] != w.ok {
			t.Errorf("status %d = %+v, want url=%s ok=%v", i, s, w.url, w.ok)
		}
	}
	if res.CostNanoUSD == nil || *res.CostNanoUSD != 10_000_000 {
		t.Errorf("cost = %v, want 10000000 nano", res.CostNanoUSD)
	}
}

func TestReadFailsWhenNothingRead(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	srv.Respond("/contents", map[string]any{
		"results": []any{},
		"statuses": []any{
			map[string]any{"id": "https://fail.com", "status": "error", "error": map[string]any{"tag": "CRAWL_TIMEOUT"}},
		},
	})
	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionRead, map[string]any{
		"urls": []string{"https://fail.com"},
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.OK || res.Err != research.ErrCodeReadFailed {
		t.Errorf("want read_failed, got OK=%v err=%q", res.OK, res.Err)
	}
	if len(res.Artifacts) != 0 {
		t.Errorf("want no artifacts on total failure, got %d", len(res.Artifacts))
	}
}

func TestFindReturnsCandidates(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	srv.Respond("/findSimilar", map[string]any{
		"results": []any{map[string]any{
			"url": "https://similar.com", "title": "Similar", "text": "body",
		}},
		"costDollars": map[string]any{"total": 0.0025},
	})
	res, err := newChannel(t, srv).Execute(context.Background(), exec(research.ActionFind, map[string]any{
		"url": "https://seed.com",
	}))
	if err != nil || !res.OK {
		t.Fatalf("find failed: %+v %v", res, err)
	}
	if len(res.Artifacts) != 0 {
		t.Errorf("find must not produce artifacts, got %d", len(res.Artifacts))
	}
	if got := len(res.Output["results"].([]any)); got != 1 {
		t.Errorf("want 1 candidate, got %d", got)
	}
	if res.CostNanoUSD == nil || *res.CostNanoUSD != 2_500_000 {
		t.Errorf("cost = %v, want 2500000 nano", res.CostNanoUSD)
	}
	// The fake proves the channel sent the configured key and the seed URL.
	d := srv.Dispatches()
	if len(d) != 1 || d[0].Path != "/findSimilar" || d[0].Body["url"] != "https://seed.com" {
		t.Errorf("unexpected dispatch: %+v", d)
	}
}

func TestResearchRejectsOversizedRequestsBeforeDispatch(t *testing.T) {
	cases := []struct {
		name   string
		action string
		params map[string]any
	}{
		{name: "search expansion", action: research.ActionSearch, params: map[string]any{"query": "x", "num_results": float64(11)}},
		{name: "deep search expansion", action: research.ActionDeepSearch, params: map[string]any{"query": "x", "num_results": float64(11)}},
		{name: "find expansion", action: research.ActionFind, params: map[string]any{"url": "https://example.com", "num_results": 100}},
		{name: "fractional count", action: research.ActionSearch, params: map[string]any{"query": "x", "num_results": 1.5}},
		{name: "zero count", action: research.ActionSearch, params: map[string]any{"query": "x", "num_results": 0}},
		{name: "non numeric count", action: research.ActionSearch, params: map[string]any{"query": "x", "num_results": "10"}},
		{name: "oversized retrieval", action: research.ActionRead, params: map[string]any{"urls": []string{"https://a.com", "https://b.com", "https://c.com", "https://d.com", "https://e.com", "https://f.com"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := exatest.New()
			t.Cleanup(srv.Close)
			result, err := newChannel(t, srv).Execute(context.Background(), exec(tc.action, tc.params))
			if err != nil || result.OK || result.Indeterminate || result.CostNanoUSD != nil {
				t.Fatalf("result=%+v, %v", result, err)
			}
			if srv.Count() != 0 {
				t.Fatal("unsupported request reached paid provider")
			}
		})
	}
}
