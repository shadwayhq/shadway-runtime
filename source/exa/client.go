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

// defaultBaseURL is Exa's API endpoint. Tests point it at a fake backend.
const defaultBaseURL = "https://api.exa.ai"

const (
	maxRequestBodyBytes  = 256 << 10
	maxResponseBodyBytes = 16 << 20
	nanoPerDollar        = 1_000_000_000
)

// errTransient marks a failure a later retry might clear (a 5xx, a 429, a
// transport error); errRejected marks a definitive refusal (a 4xx). The adapter
// maps neither to a source sentinel — a fetch miss is signalled by Exa's
// per-URL status, not by the transport — so these stay internal.
var (
	errTransient = errors.New("exa: transient backend failure")
	errRejected  = errors.New("exa: request rejected")
)

// client is the minimal Exa REST client the source adapter needs: search for
// candidates and contents to fetch a page's text. It is stdlib-only so the
// adapter stays inside the core module's dependency boundary.
type client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

func newClient(apiKey, baseURL string, httpClient *http.Client) (*client, error) {
	if apiKey == "" {
		return nil, errors.New("exa: api key is required")
	}
	base := baseURL
	if base == "" {
		base = defaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("exa: invalid base url: %w", err)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &client{apiKey: apiKey, baseURL: strings.TrimRight(base, "/"), http: httpClient}, nil
}

// hit is one result Exa returns. Exa uses "id" and "url" interchangeably for
// the canonical URL; the client prefers url.
type hit struct {
	ID            string `json:"id"`
	URL           string `json:"url"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	PublishedDate string `json:"publishedDate"`
	Text          string `json:"text"`
}

func (h hit) canonicalURL() string {
	if h.URL != "" {
		return h.URL
	}
	return h.ID
}

type wireCost struct {
	Total json.Number `json:"total"`
}

// searchParams is one /search call. IncludeDomains and ExcludeDomains carry the
// effective source scope: Exa restricts or removes results from those hosts.
type searchParams struct {
	Query          string
	NumResults     int
	Category       string
	TextMaxChars   int
	IncludeDomains []string
	ExcludeDomains []string
}

type searchResult struct {
	Hits        []hit
	CostNanoUSD int64
}

func (c *client) search(ctx context.Context, p searchParams) (searchResult, error) {
	body := map[string]any{"query": p.Query, "type": "auto"}
	if p.NumResults > 0 {
		body["numResults"] = p.NumResults
	}
	if p.Category != "" {
		body["category"] = p.Category
	}
	if len(p.IncludeDomains) > 0 {
		body["includeDomains"] = p.IncludeDomains
	}
	if len(p.ExcludeDomains) > 0 {
		body["excludeDomains"] = p.ExcludeDomains
	}
	if p.TextMaxChars > 0 {
		body["contents"] = map[string]any{"text": map[string]any{"maxCharacters": p.TextMaxChars}}
	}
	var resp struct {
		Results []hit    `json:"results"`
		Cost    wireCost `json:"costDollars"`
	}
	if err := c.do(ctx, "/search", body, &resp); err != nil {
		return searchResult{}, err
	}
	return searchResult{Hits: resp.Results, CostNanoUSD: dollarsToNano(resp.Cost.Total)}, nil
}

// contentsResult pairs the retrieved document with its retrieval outcome. A URL
// Exa could not fetch comes back with OK false, which the adapter turns into
// source.ErrNotFound rather than failing on the transport.
type contentsResult struct {
	Doc         hit
	OK          bool
	CostNanoUSD int64
}

func (c *client) contents(ctx context.Context, pageURL string, textMaxChars int) (contentsResult, error) {
	text := any(true)
	if textMaxChars > 0 {
		text = map[string]any{"maxCharacters": textMaxChars}
	}
	body := map[string]any{"urls": []string{pageURL}, "text": text}
	var resp struct {
		Results  []hit `json:"results"`
		Statuses []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"statuses"`
		Cost wireCost `json:"costDollars"`
	}
	if err := c.do(ctx, "/contents", body, &resp); err != nil {
		return contentsResult{}, err
	}
	res := contentsResult{CostNanoUSD: dollarsToNano(resp.Cost.Total)}
	if len(resp.Results) > 0 {
		res.Doc = resp.Results[0]
		res.OK = true
	}
	// An explicit non-success status overrides a stray result: Exa reports a
	// URL it could not retrieve here, and the adapter must not fetch a document
	// it did not actually get.
	for _, s := range resp.Statuses {
		if s.ID == pageURL && s.Status != "success" {
			res.OK = false
		}
	}
	return res, nil
}

func (c *client) do(ctx context.Context, path string, reqBody, out any) error {
	buf, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("exa: marshal request: %w", err)
	}
	if len(buf) > maxRequestBodyBytes {
		return fmt.Errorf("%w: request exceeds size limit", errRejected)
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
		return fmt.Errorf("%w: %v", errTransient, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return fmt.Errorf("%w: read response: %v", errTransient, err)
	}
	if resp.StatusCode/100 != 2 {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
			return fmt.Errorf("%w: http %d", errTransient, resp.StatusCode)
		}
		return fmt.Errorf("%w: http %d", errRejected, resp.StatusCode)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("exa: decode response: %w", err)
	}
	return nil
}

// dollarsToNano converts Exa's decimal dollar cost to int64 nano-USD by string
// math, never a float, so a fraction of a cent meters exactly. A value the
// client cannot parse meters as zero: a malformed cost must never fabricate a
// charge.
func dollarsToNano(n json.Number) int64 {
	s := strings.TrimSpace(n.String())
	if s == "" {
		return 0
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "-"), "+")
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) < 9 {
		frac += strings.Repeat("0", 9-len(frac))
	} else {
		frac = frac[:9]
	}
	value, ok := parseDigits(whole)
	if !ok {
		return 0
	}
	fracValue, ok := parseDigits(frac)
	if !ok {
		return 0
	}
	total := value*nanoPerDollar + fracValue
	if neg {
		return -total
	}
	return total
}

func parseDigits(s string) (int64, bool) {
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int64(r-'0')
	}
	return n, true
}
