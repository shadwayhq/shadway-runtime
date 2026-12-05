// Package exa is the research provider's execution backend: a hand-written
// client for the Exa REST API and the typed error taxonomy the channel
// branches on. It is internal BY DESIGN: the provider's public surface is
// vendor-free, and this package is the part that gets deleted or swapped if
// research moves to another search backend — nothing outside the module can
// grow a dependency on it in the meantime.
//
// The client is stdlib-only on purpose. The API surface the provider needs is
// three endpoints; a vendor SDK dependency would be one more thing to unwind
// at exit, and this module's go.mod promises core-SDK + stdlib only.
package exa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is Exa's API endpoint. Overridable for tests (the fake
// backend) and for pinning during an API migration.
const DefaultBaseURL = "https://api.exa.ai"

const (
	maxRequestBodyBytes  = 256 << 10
	maxResponseBodyBytes = 16 << 20
)

// errTransient marks a failure whose effect on a read is "try again later": a
// 5xx, a 429, or a transport error. Reads have no side effect, so the channel
// uses it only to set Indeterminate for retry ergonomics. errRejected marks a
// definitive refusal (a 4xx that no retry fixes). Callers match with
// [errors.Is] through the wrapping the request helper applies.
var (
	errTransient = errors.New("exa: transient backend failure")
	errRejected  = errors.New("exa: request rejected")
)

// ErrRequestTooLarge is a definitive local refusal: no HTTP request was sent.
var ErrRequestTooLarge = errors.New("exa: api request exceeds size limit")

// IsIndeterminate reports whether err is a transient backend failure — the
// signal the channel turns into Result.Indeterminate.
func IsIndeterminate(err error) bool { return errors.Is(err, errTransient) }

// Config configures one Client. APIKey is the deployment's Exa key —
// construction-time material that never rides in a task, a Result, or an error
// string.
type Config struct {
	APIKey  string
	BaseURL string // DefaultBaseURL when empty
	// HTTPClient overrides the default client (30s timeout). Injected for
	// tests; production keeps the default.
	HTTPClient *http.Client
}

// Client is a minimal, deliberately incomplete Exa client: exactly the calls
// the provider makes, nothing speculative.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// NewClient validates cfg and returns a ready client. An empty APIKey is a
// wiring error: every Exa call needs one, and the provider does not register
// without a key.
func NewClient(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("exa: APIKey is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("exa: invalid base url: %w", err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		apiKey:  cfg.APIKey,
		baseURL: strings.TrimRight(base, "/"),
		http:    httpClient,
	}, nil
}

// Result is one search, find, or contents hit: a candidate reference plus the
// text Exa returned when text was requested. It carries no bytes to store —
// the provider's read action fetches the page's text as an artifact.
type Result struct {
	URL           string
	Title         string
	Author        string
	PublishedDate string
	Text          string
}

// SearchParams is one /search call. TextMaxChars > 0 asks Exa to return each
// hit's text clipped to that many characters (a snippet), so search need not
// be followed by a separate contents call to preview a result.
type SearchParams struct {
	Query              string
	Deep               bool
	NumResults         int
	Category           string
	StartPublishedDate string
	EndPublishedDate   string
	TextMaxChars       int
}

// SearchResponse is a /search or /findSimilar result set with its metered
// cost in nano-USD; nil means unavailable or unrepresentable.
type SearchResponse struct {
	Results     []Result
	CostNanoUSD *int64
}

// ContentsParams is one /contents call: fetch the full text of known URLs.
type ContentsParams struct {
	URLs         []string
	TextMaxChars int
}

// ContentStatus is Exa's per-URL outcome for a /contents call. A URL Exa could
// not retrieve appears here with OK false and the vendor's reason, so the
// provider can report a partial read rather than failing the whole action.
type ContentStatus struct {
	URL   string
	OK    bool
	Error string
}

// ContentsResponse pairs the retrieved documents with the per-URL statuses and
// the metered cost.
type ContentsResponse struct {
	Results     []Result
	Statuses    []ContentStatus
	CostNanoUSD *int64
}

// FindSimilarParams is one /findSimilar call: pages like a given URL.
type FindSimilarParams struct {
	URL        string
	NumResults int
}

// wireResult is the JSON shape of one hit. Exa uses "id" and "url"
// interchangeably for the canonical URL; the client prefers url.
type wireResult struct {
	ID            string `json:"id"`
	URL           string `json:"url"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	PublishedDate string `json:"publishedDate"`
	Text          string `json:"text"`
}

func (w wireResult) result() Result {
	u := w.URL
	if u == "" {
		u = w.ID
	}
	return Result{URL: u, Title: w.Title, Author: w.Author, PublishedDate: w.PublishedDate, Text: w.Text}
}

// wireCost is Exa's cost envelope. Total is decoded as json.Number and
// converted to nano-USD through decimal string math, never a float, so a
// fraction of a cent meters exactly.
type wireCost struct {
	Total json.Number `json:"total"`
}

type wireStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  struct {
		Tag string `json:"tag"`
	} `json:"error"`
}

// Search runs one /search. It returns candidate references; the caller's read
// action is what turns a chosen URL into a stored artifact.
func (c *Client) Search(ctx context.Context, p SearchParams) (SearchResponse, error) {
	body := map[string]any{"query": p.Query, "type": "auto"}
	if p.Deep {
		body["type"] = "deep"
	}
	if p.NumResults > 0 {
		body["numResults"] = p.NumResults
	}
	if p.Category != "" {
		body["category"] = p.Category
	}
	if p.StartPublishedDate != "" {
		body["startPublishedDate"] = p.StartPublishedDate
	}
	if p.EndPublishedDate != "" {
		body["endPublishedDate"] = p.EndPublishedDate
	}
	if p.TextMaxChars > 0 {
		body["contents"] = map[string]any{"text": map[string]any{"maxCharacters": p.TextMaxChars}}
	}
	var resp struct {
		Results []wireResult `json:"results"`
		Cost    wireCost     `json:"costDollars"`
	}
	if err := c.do(ctx, "/search", body, &resp); err != nil {
		return SearchResponse{}, err
	}
	return SearchResponse{Results: results(resp.Results), CostNanoUSD: dollarsToNano(resp.Cost.Total)}, nil
}

// FindSimilar runs one /findSimilar: candidates resembling a URL the caller
// already has.
func (c *Client) FindSimilar(ctx context.Context, p FindSimilarParams) (SearchResponse, error) {
	body := map[string]any{"url": p.URL}
	if p.NumResults > 0 {
		body["numResults"] = p.NumResults
	}
	var resp struct {
		Results []wireResult `json:"results"`
		Cost    wireCost     `json:"costDollars"`
	}
	if err := c.do(ctx, "/findSimilar", body, &resp); err != nil {
		return SearchResponse{}, err
	}
	return SearchResponse{Results: results(resp.Results), CostNanoUSD: dollarsToNano(resp.Cost.Total)}, nil
}

// Contents runs one /contents: the full text of known URLs, with a per-URL
// status for any Exa could not retrieve.
func (c *Client) Contents(ctx context.Context, p ContentsParams) (ContentsResponse, error) {
	text := any(true)
	if p.TextMaxChars > 0 {
		text = map[string]any{"maxCharacters": p.TextMaxChars}
	}
	body := map[string]any{"urls": p.URLs, "text": text}
	var resp struct {
		Results  []wireResult `json:"results"`
		Statuses []wireStatus `json:"statuses"`
		Cost     wireCost     `json:"costDollars"`
	}
	if err := c.do(ctx, "/contents", body, &resp); err != nil {
		return ContentsResponse{}, err
	}
	statuses := make([]ContentStatus, 0, len(resp.Statuses))
	for _, s := range resp.Statuses {
		st := ContentStatus{URL: s.ID, OK: s.Status == "success"}
		if !st.OK {
			st.Error = s.Error.Tag
			if st.Error == "" {
				st.Error = s.Status
			}
		}
		statuses = append(statuses, st)
	}
	return ContentsResponse{Results: results(resp.Results), Statuses: statuses, CostNanoUSD: dollarsToNano(resp.Cost.Total)}, nil
}

func results(ws []wireResult) []Result {
	out := make([]Result, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.result())
	}
	return out
}

// do sends one JSON POST and decodes the response. It classifies the outcome
// into the transient/rejected taxonomy the channel branches on; it never
// returns a raw vendor error string to the caller.
func (c *Client) do(ctx context.Context, path string, reqBody any, out any) error {
	buf, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("exa: marshal request: %w", err)
	}
	if len(buf) > maxRequestBodyBytes {
		return ErrRequestTooLarge
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("exa: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		// A transport error on a read leaves the read simply undone; classify
		// it transient so the channel reports it as retryable.
		return fmt.Errorf("%w: %v", errTransient, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return fmt.Errorf("%w: read response: %v", errTransient, err)
	}
	if resp.StatusCode/100 != 2 {
		return classifyStatus(resp.StatusCode)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("exa: decode response: %w", err)
	}
	return nil
}

// classifyStatus maps an HTTP status to the taxonomy. 429 and 5xx are
// transient; every other non-2xx is a definitive rejection.
func classifyStatus(code int) error {
	if code == http.StatusTooManyRequests || code/100 == 5 {
		return fmt.Errorf("%w: http %d", errTransient, code)
	}
	return fmt.Errorf("%w: http %d", errRejected, code)
}
