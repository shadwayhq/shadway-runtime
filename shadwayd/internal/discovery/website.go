package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Website reads a company's public site. Exa fetches the pages, so the
// runtime never opens a connection to an address a person typed.
type Website interface {
	// Read returns the text of the site's home page and its about, team and
	// careers pages, as one document with each page under its URL.
	Read(ctx context.Context, domain string) (Site, error)
	// Find returns the domain of a company's own website from its name, or
	// "" when no result is clearly the company.
	Find(ctx context.Context, company string) (string, error)
}

// Site is a website's readable text.
type Site struct {
	Domain string
	Text   string
	// HasCareers is true when one of the pages read is a careers or jobs
	// page, which is the only place an open-roles count may come from.
	HasCareers bool
}

// Exa is a Website backed by Exa's contents and search APIs.
type Exa struct {
	APIKey  string
	BaseURL string
	HTTP    *http.Client
}

const exaBaseURL = "https://api.exa.ai"

func (e *Exa) post(ctx context.Context, path string, body, out any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	base := e.BaseURL
	if base == "" {
		base = exaBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", e.APIKey)
	client := e.HTTP
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("discovery: exa %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("discovery: exa %s: read: %w", path, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("discovery: exa %s: http %d", path, resp.StatusCode)
	}
	return json.Unmarshal(raw, out)
}

type exaPage struct {
	URL      string    `json:"url"`
	Title    string    `json:"title"`
	Text     string    `json:"text"`
	Subpages []exaPage `json:"subpages"`
}

func (e *Exa) Read(ctx context.Context, domain string) (Site, error) {
	var out struct {
		Results []exaPage `json:"results"`
	}
	err := e.post(ctx, "/contents", map[string]any{
		"urls":          []string{"https://" + domain},
		"text":          map[string]any{"maxCharacters": 5000},
		"subpages":      4,
		"subpageTarget": []string{"about", "company", "team", "careers", "jobs"},
		"livecrawl":     "fallback",
	}, &out)
	if err != nil {
		return Site{}, err
	}
	site := Site{Domain: domain}
	var b strings.Builder
	var add func(p exaPage)
	add = func(p exaPage) {
		if strings.TrimSpace(p.Text) == "" || b.Len() > 14000 {
			return
		}
		lower := strings.ToLower(p.URL)
		if strings.Contains(lower, "career") || strings.Contains(lower, "/jobs") {
			site.HasCareers = true
		}
		fmt.Fprintf(&b, "## %s\n%s\n\n", p.URL, clip(p.Text, 5000))
		for _, s := range p.Subpages {
			add(s)
		}
	}
	for _, r := range out.Results {
		add(r)
	}
	site.Text = b.String()
	return site, nil
}

func (e *Exa) Find(ctx context.Context, company string) (string, error) {
	var out struct {
		Results []exaPage `json:"results"`
	}
	err := e.post(ctx, "/search", map[string]any{
		"query":      company + " company official website",
		"numResults": 3,
		"type":       "auto",
		"category":   "company",
	}, &out)
	if err != nil {
		return "", err
	}
	want := normalizeCompany(company)
	for _, r := range out.Results {
		u, err := url.Parse(r.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		// Accept a result only when the company's name is plainly in its
		// domain or title; a near miss would personalize Home with someone
		// else's company.
		if strings.Contains(normalizeCompany(host), want) || strings.Contains(normalizeCompany(r.Title), want) {
			return host, nil
		}
	}
	return "", nil
}

func normalizeCompany(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	for _, suffix := range []string{"incorporated", "inc", "llc", "ltd", "limited", "gmbh", "corp", "co"} {
		out = strings.TrimSuffix(out, suffix)
	}
	return out
}

// hintDomain reads a "Where do you work?" answer: a website or address
// yields its domain directly; anything else is a company name.
func hintDomain(hint string) string {
	h := strings.ToLower(strings.TrimSpace(hint))
	if h == "" || strings.Contains(h, " ") {
		return ""
	}
	if at := strings.LastIndexByte(h, '@'); at >= 0 {
		h = h[at+1:]
	}
	if !strings.Contains(h, "://") {
		h = "https://" + h
	}
	u, err := url.Parse(h)
	if err != nil || !strings.Contains(u.Hostname(), ".") {
		return ""
	}
	host := strings.TrimPrefix(u.Hostname(), "www.")
	if IsPersonalDomain(host) {
		return ""
	}
	return host
}
