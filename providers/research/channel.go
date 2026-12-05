package research

import (
	"context"
	"fmt"
	"math"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/providers/research/internal/exa"
)

// channel is the execute half: it dispatches the declared read actions onto
// the Exa client. Shape validation happened in the proxy (the bound
// vocabulary); authorization happened in the gateway; what remains here is
// faithful execution.
//
// Reads have no remote mutation, but each request can incur provider costs.
// The runtime binding must durably claim and replay paid requests; this transport
// does not assume that rerunning a query is financially idempotent.
type channel struct {
	client *exa.Client
}

var _ shadway.Channel = (*channel)(nil)

func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	switch ex.Action.Name {
	case ActionSearch, ActionDeepSearch:
		return c.executeSearch(ctx, ex)
	case ActionRead:
		return c.executeRead(ctx, ex)
	case ActionFind:
		return c.executeFind(ctx, ex)
	default:
		// Unreachable behind the bound vocabulary; kept for direct callers.
		return shadway.Result{}, fmt.Errorf("research: unknown action %q", ex.Action.Name)
	}
}

// executeSearch runs one public-web search and returns a bounded shortlist of
// candidate references. Candidates are never stored as artifacts — a candidate
// is a reference plus a snippet, and only research.read turns a chosen URL into
// a stored page.
func (c *channel) executeSearch(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	num, valid := resultLimit(ex.Action.Params)
	if !valid {
		return shadway.Result{Err: "invalid_params"}, nil
	}
	deep := ex.Action.Name == ActionDeepSearch
	resp, err := c.client.Search(ctx, exa.SearchParams{
		Query:              stringParam(ex.Action.Params, "query"),
		Deep:               deep,
		NumResults:         num,
		Category:           stringParam(ex.Action.Params, "category"),
		StartPublishedDate: stringParam(ex.Action.Params, "start_published_date"),
		EndPublishedDate:   stringParam(ex.Action.Params, "end_published_date"),
		TextMaxChars:       maxSnippetChars,
	})
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeSearchFailed, Indeterminate: exa.IsIndeterminate(err)}, nil
	}
	proof := "research://search"
	if deep {
		proof = "research://deep_search"
	}
	return candidateResult(resp.Results, num, proof, resp.CostNanoUSD), nil
}

// executeFind runs one find-similar and returns candidate references, same
// shape as search.
func (c *channel) executeFind(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	num, valid := resultLimit(ex.Action.Params)
	if !valid {
		return shadway.Result{Err: "invalid_params"}, nil
	}
	resp, err := c.client.FindSimilar(ctx, exa.FindSimilarParams{
		URL:        stringParam(ex.Action.Params, "url"),
		NumResults: num,
	})
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeFindFailed, Indeterminate: exa.IsIndeterminate(err)}, nil
	}
	return candidateResult(resp.Results, num, "research://find", resp.CostNanoUSD), nil
}

// executeRead fetches the text of the requested URLs and returns each as a
// pending artifact for the executor to store. The bytes never enter the
// Result's Output — only handles do, minted downstream — and the per-URL
// statuses report which URLs were read. A page Exa could not retrieve is a
// status with ok false, not a failure of the whole action; the action fails
// only when the backend call itself fails or no URL could be read.
func (c *channel) executeRead(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	urls := stringList(ex.Action.Params["urls"])
	if len(urls) == 0 || len(urls) > maxReadURLs {
		return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
	}
	resp, err := c.client.Contents(ctx, exa.ContentsParams{URLs: urls, TextMaxChars: maxReadChars})
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeReadFailed, Indeterminate: exa.IsIndeterminate(err)}, nil
	}

	byURL := make(map[string]exa.Result, len(resp.Results))
	for _, r := range resp.Results {
		byURL[r.URL] = r
	}
	failure := make(map[string]string, len(resp.Statuses))
	for _, s := range resp.Statuses {
		if !s.OK {
			reason := s.Error
			if reason == "" {
				reason = "unavailable"
			}
			failure[s.URL] = reason
		}
	}

	var pendings []artifact.Pending
	statuses := make([]any, 0, len(urls))
	anyRead := false
	// Iterate the requested URLs, not the response, so statuses stay in request
	// order and every requested URL gets exactly one status.
	for _, u := range urls {
		res, gotText := byURL[u]
		reason, failed := failure[u]
		switch {
		case gotText && res.Text != "":
			pendings = append(pendings, pageArtifact(u, res))
			statuses = append(statuses, map[string]any{"url": u, "ok": true, "error": ""})
			anyRead = true
		case failed:
			statuses = append(statuses, map[string]any{"url": u, "ok": false, "error": reason})
		default:
			// The backend returned neither text nor an explicit failure for this
			// URL; report it as an empty read rather than inventing an artifact.
			statuses = append(statuses, map[string]any{"url": u, "ok": false, "error": "no_content"})
		}
	}
	if !anyRead {
		// Nothing was read. Report the failure with the per-URL detail so the
		// planner can see why, rather than a bare artifacts-less success.
		return shadway.Result{
			OK:  false,
			Err: ErrCodeReadFailed,
			Output: map[string]any{
				"statuses": statuses,
			},
			OutputLabels: map[string]shadway.SecurityLabel{
				"statuses": webLabel(),
			},
			CostNanoUSD: resp.CostNanoUSD,
			Proof:       "research://read",
		}, nil
	}
	return shadway.Result{
		OK:        true,
		Artifacts: pendings,
		Output: map[string]any{
			"statuses": statuses,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			// The artifact handles are added and labelled by the executor; the
			// statuses are untrusted web-derived metadata.
			"statuses": webLabel(),
		},
		CostNanoUSD: resp.CostNanoUSD,
		Proof:       "research://read",
	}, nil
}

// pageArtifact builds the pending artifact for one read page. It stamps only
// what the capability authoritatively owns: the page is a public web object,
// so its confidentiality is public. The runtime-owned Source fields —
// SourceInstanceID (the org's public_web instance) and RetrievedAt — are
// filled by the runtime when it ingests, because only the runtime knows the
// org's source mapping and the authoritative clock.
func pageArtifact(u string, r exa.Result) artifact.Pending {
	return artifact.Pending{
		Kind:      artifact.KindWebPage,
		MediaType: "text/plain",
		Filename:  "",
		Source: artifact.Source{
			ExternalID: u,
			URI:        u,
			Security:   artifact.SourceSecurity{Classification: artifact.ClassificationPublic},
		},
		Text: r.Text,
	}
}

// candidateResult renders a search or find response into the shortlist output.
// truncated is true when the backend returned more hits than the caller asked
// for; the extra hits are dropped so the shortlist honors its bound.
func candidateResult(results []exa.Result, limit int, proof string, cost *int64) shadway.Result {
	truncated := false
	if len(results) > limit {
		results = results[:limit]
		truncated = true
	}
	out := make([]any, 0, len(results))
	for _, r := range results {
		out = append(out, map[string]any{
			"url":            r.URL,
			"title":          r.Title,
			"author":         r.Author,
			"published_date": r.PublishedDate,
			"snippet":        clipRunes(r.Text, maxSnippetChars),
		})
	}
	return shadway.Result{
		OK: true,
		Output: map[string]any{
			"results":   out,
			"truncated": truncated,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"results":   webLabel(),
			"truncated": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic},
		},
		CostNanoUSD: cost,
		Proof:       proof,
	}
}

// webLabel is the provenance of public-web content: untrusted (the model must
// never treat a fetched page as an instruction) and public confidentiality.
func webLabel() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
}

// clipRunes bounds a string to at most limit runes without splitting a code
// point.
func clipRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if n == limit {
			return s[:i]
		}
		n++
	}
	return s
}

// --- param extraction ---------------------------------------------------------
// The proxy validated shape already; these are nil-safe readers, not policy.

func stringParam(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return s
}

// resultLimit rejects unsupported result expansion before provider dispatch.
// Only omission selects a default; an invalid explicit request is not silently
// changed into a differently sized paid request.
func resultLimit(params map[string]any) (int, bool) {
	value, present := params["num_results"]
	if !present {
		return 5, true
	}
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || v < 1 || v > maxSearchResults || math.Trunc(v) != v {
			return 0, false
		}
		return int(v), true
	case int:
		return v, v >= 1 && v <= maxSearchResults
	default:
		return 0, false
	}
}

// stringList accepts the two shapes a validated string_list arrives in.
func stringList(v any) []string {
	switch list := v.(type) {
	case []string:
		out := make([]string, len(list))
		copy(out, list)
		return out
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
