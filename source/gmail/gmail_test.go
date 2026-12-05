package gmail_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/gmail"
	"github.com/shadwayhq/shadway-runtime/source/sourcetest"
)

// message is one email the fake Composio backend holds.
type message struct {
	id, subject, text string
	labels            []string
}

var corpus = []message{
	{id: "m1", subject: "Withdrawal policy", text: "the university withdrawal policy and refund schedule", labels: []string{"SCHOOL"}},
	{id: "m2", subject: "Withdrawal deadline", text: "reminder about the withdrawal policy deadline", labels: []string{"SCHOOL", "URGENT"}},
	{id: "m3", subject: "Misc thread", text: "an unrelated withdrawal policy discussion", labels: []string{"OTHER"}},
}

// fakeComposio answers the two tool-execute endpoints the adapter calls. It
// keys off the slug in the request path and records the last search query so a
// test can assert the exact Gmail query the adapter built.
type fakeComposio struct {
	lastQuery string
}

func (f *fakeComposio) RoundTrip(r *http.Request) (*http.Response, error) {
	slug := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	var req struct {
		Arguments struct {
			Query     string `json:"query"`
			MessageID string `json:"message_id"`
		} `json:"arguments"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &req)

	switch slug {
	case "GMAIL_FETCH_EMAILS":
		f.lastQuery = req.Arguments.Query
		return jsonResponse(map[string]any{
			"successful": true,
			"data":       map[string]any{"messages": searchCorpus(req.Arguments.Query)},
		}), nil
	case "GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID":
		for _, m := range corpus {
			if m.id == req.Arguments.MessageID {
				return jsonResponse(map[string]any{
					"successful": true,
					"data": map[string]any{
						"messageId":   m.id,
						"subject":     m.subject,
						"messageText": m.text,
					},
				}), nil
			}
		}
		return jsonResponse(map[string]any{"successful": false, "data": map[string]any{}}), nil
	default:
		return jsonResponse(map[string]any{"successful": false, "data": map[string]any{}}), nil
	}
}

// searchCorpus mirrors Gmail's search semantics closely enough to make scope
// observable: every text term must appear, every label: term must be present,
// and no -label: term may be. Order follows the corpus so candidates are
// deterministic.
func searchCorpus(query string) []any {
	var terms, want, deny []string
	for _, tok := range strings.Fields(query) {
		switch {
		case strings.HasPrefix(tok, "-label:"):
			deny = append(deny, strings.TrimPrefix(tok, "-label:"))
		case strings.HasPrefix(tok, "label:"):
			want = append(want, strings.TrimPrefix(tok, "label:"))
		case strings.HasPrefix(tok, "after:"), strings.HasPrefix(tok, "before:"):
			// Date bounds are not modeled by the fake.
		default:
			terms = append(terms, strings.ToLower(tok))
		}
	}
	var out []any
	for _, m := range corpus {
		if !allIn(terms, strings.ToLower(m.subject+" "+m.text)) {
			continue
		}
		if !hasAll(m.labels, want) || hasAny(m.labels, deny) {
			continue
		}
		out = append(out, map[string]any{
			"messageId":    m.id,
			"subject":      m.subject,
			"snippet":      m.text,
			"internalDate": "1609459200000",
		})
	}
	return out
}

func newSource(t *testing.T, f *fakeComposio) *gmail.Source {
	t.Helper()
	s, err := gmail.New(gmail.Config{
		APIKey:             "test-key",
		BaseURL:            "https://backend.test/api/v3.1",
		UserID:             "user_1",
		ConnectedAccountID: "acct_1",
		HTTPClient:         &http.Client{Transport: f},
	})
	if err != nil {
		t.Fatalf("new source: %v", err)
	}
	return s
}

// TestConformance runs the shared adapter suite. NarrowScope adds the URGENT
// label to the SCHOOL scope, which ANDs into the Gmail query and returns strictly
// fewer messages than SCHOOL alone.
func TestConformance(t *testing.T) {
	sourcetest.Run(t, sourcetest.Harness{
		Source:      newSource(t, &fakeComposio{}),
		Query:       "withdrawal policy",
		Scope:       source.Scope{Include: map[string][]string{"label": {"SCHOOL"}}},
		NarrowScope: source.Scope{Include: map[string][]string{"label": {"SCHOOL", "URGENT"}}},
		MissingRef:  source.Ref{SourceInstanceID: "src_gmail_org1", ExternalID: "nope"},
	})
}

// TestSearchBuildsGmailQuery proves scope and the date window are rendered into
// the Gmail query string exactly, including label inclusion and exclusion.
func TestSearchBuildsGmailQuery(t *testing.T) {
	f := &fakeComposio{}
	s := newSource(t, f)
	after := time.Unix(1609459200, 0)
	before := time.Unix(1612137600, 0)

	_, err := s.Search(context.Background(), source.SearchRequest{
		Query:  "withdrawal policy",
		Scope:  source.Scope{Include: map[string][]string{"label": {"SCHOOL"}}, Exclude: map[string][]string{"label": {"SPAM"}}},
		After:  &after,
		Before: &before,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	for _, want := range []string{"withdrawal policy", "label:SCHOOL", "-label:SPAM", "after:1609459200", "before:1612137600"} {
		if !strings.Contains(f.lastQuery, want) {
			t.Errorf("query %q missing %q", f.lastQuery, want)
		}
	}
}

// TestFetchIsAttributed proves a fetch turns a message id into a confidential
// email_message artifact attributed to the ref, and that two fetches agree.
func TestFetchIsAttributed(t *testing.T) {
	s := newSource(t, &fakeComposio{})
	ref := source.Ref{SourceInstanceID: "src_gmail_org1", ExternalID: "m1"}

	got, err := s.Fetch(context.Background(), ref, source.FetchOptions{WantText: true})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.Pending == nil {
		t.Fatal("fetch returned no pending artifact")
	}
	if got.Pending.Kind != "email_message" {
		t.Errorf("kind = %q, want email_message", got.Pending.Kind)
	}
	if got.Pending.Source.ExternalID != ref.ExternalID {
		t.Errorf("external id = %q, want %q", got.Pending.Source.ExternalID, ref.ExternalID)
	}
	if got.Pending.Source.SourceInstanceID != ref.SourceInstanceID {
		t.Errorf("instance id = %q, want %q", got.Pending.Source.SourceInstanceID, ref.SourceInstanceID)
	}
	if got.Pending.Source.Security.Classification != "confidential" {
		t.Errorf("classification = %q, want confidential", got.Pending.Source.Security.Classification)
	}
	if !strings.Contains(got.Pending.Text, "refund schedule") {
		t.Errorf("body missing: %q", got.Pending.Text)
	}

	again, err := s.Fetch(context.Background(), ref, source.FetchOptions{})
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if readAll(t, got) != readAll(t, again) {
		t.Error("two fetches returned different bytes")
	}
}

// TestUnknownFilterIsRejected proves an undeclared filter fails closed.
func TestUnknownFilterIsRejected(t *testing.T) {
	s := newSource(t, &fakeComposio{})
	_, err := s.Search(context.Background(), source.SearchRequest{
		Query: "policy", Filters: map[string]string{"from": "dean@example.edu"},
	})
	if err != source.ErrUnsupportedFilter {
		t.Errorf("err = %v, want ErrUnsupportedFilter", err)
	}
}

// TestUnexpressibleScopeIsRefused proves a scope key the mailbox cannot honor
// fails closed rather than running unnarrowed.
func TestUnexpressibleScopeIsRefused(t *testing.T) {
	s := newSource(t, &fakeComposio{})
	_, err := s.Search(context.Background(), source.SearchRequest{
		Query: "policy", Scope: source.Scope{Include: map[string][]string{"folder": {"inbox"}}},
	})
	if err != source.ErrScope {
		t.Errorf("err = %v, want ErrScope", err)
	}
}

// TestOversizeMessageIsRejected proves the byte bound is enforced.
func TestOversizeMessageIsRejected(t *testing.T) {
	s := newSource(t, &fakeComposio{})
	ref := source.Ref{SourceInstanceID: "src_gmail_org1", ExternalID: "m1"}
	_, err := s.Fetch(context.Background(), ref, source.FetchOptions{MaxBytes: 4})
	if err != source.ErrTooLarge {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func readAll(t *testing.T, f source.Fetched) string {
	t.Helper()
	rc, err := f.Pending.Content.Open()
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(b)
}

func jsonResponse(v any) *http.Response {
	b, _ := json.Marshal(v)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(b))),
	}
}

func allIn(terms []string, hay string) bool {
	for _, t := range terms {
		if !strings.Contains(hay, t) {
			return false
		}
	}
	return true
}

func hasAll(set, want []string) bool {
	for _, w := range want {
		if !contains(set, w) {
			return false
		}
	}
	return true
}

func hasAny(set, probe []string) bool {
	for _, p := range probe {
		if contains(set, p) {
			return true
		}
	}
	return false
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}
