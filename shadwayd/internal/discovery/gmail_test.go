package discovery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestComposioGmailReadsThroughProxy(t *testing.T) {
	var limited atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tools/execute/proxy" || r.Header.Get("x-api-key") != "key" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		var req proxyRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ConnectedAccountID != "ca_1" || req.Method != "GET" {
			http.Error(w, "bad account", http.StatusBadRequest)
			return
		}
		q := map[string]string{}
		for _, p := range req.Parameters {
			q[p.Name] = p.Value
		}
		reply := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status": 200}) }
		switch {
		case strings.HasSuffix(req.Endpoint, "/profile"):
			reply(map[string]any{"emailAddress": "Alex@Acme.com"})
		case strings.HasSuffix(req.Endpoint, "/messages"):
			// The first list call is rate limited; the reader must retry.
			if limited.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}, "status": 429})
				return
			}
			if !strings.Contains(q["q"], "newer_than:30d") {
				t.Errorf("query = %q", q["q"])
			}
			reply(map[string]any{"messages": []map[string]string{{"id": "m1"}}})
		case strings.HasSuffix(req.Endpoint, "/messages/m1") && q["format"] == "metadata":
			reply(map[string]any{
				"id": "m1", "threadId": "t1", "labelIds": []string{"INBOX"}, "snippet": "Can you send it by Friday?&#39;",
				"internalDate": "1791100000000",
				"payload": map[string]any{"headers": []map[string]string{
					{"name": "From", "value": "\"Park, Leo\" <Leo.Park@gmail.com>"},
					{"name": "To", "value": "Alex <alex@acme.com>, maya@acme.com"},
					{"name": "Subject", "value": "=?UTF-8?Q?Final_interview?="},
					{"name": "List-Unsubscribe", "value": "<mailto:x>"},
				}},
			})
		case strings.HasSuffix(req.Endpoint, "/messages/m1") && q["format"] == "full":
			body := base64.URLEncoding.EncodeToString([]byte("Thanks\n\nAlex Rivera\nHead of People"))
			reply(map[string]any{"id": "m1", "payload": map[string]any{"mimeType": "multipart/alternative", "parts": []map[string]any{
				{"mimeType": "text/html", "body": map[string]string{"data": "PGI+eDwvYj4"}},
				{"mimeType": "text/plain", "body": map[string]string{"data": strings.TrimRight(body, "=")}},
			}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{}, "status": 404})
		}
	}))
	defer srv.Close()

	g := &ComposioGmail{APIKey: "key", BaseURL: srv.URL, ConnectedAccountID: "ca_1"}
	ctx := context.Background()
	if a, err := g.Address(ctx); err != nil || a != "alex@acme.com" {
		t.Fatalf("address = %q, %v", a, err)
	}
	ids, _, err := g.List(ctx, inboxQuery, "")
	if err != nil || len(ids) != 1 {
		t.Fatalf("list = %v, %v", ids, err)
	}
	m, err := g.Metadata(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if m.From.Email != "leo.park@gmail.com" || m.From.Name != "Park, Leo" || len(m.To) != 2 || m.Subject != "Final interview" ||
		!m.ListUnsubscribe || m.Snippet != "Can you send it by Friday?'" || m.Date.IsZero() {
		t.Fatalf("message = %+v", m)
	}
	text, err := g.Text(ctx, "m1")
	if err != nil || !strings.Contains(text, "Head of People") {
		t.Fatalf("text = %q, %v", text, err)
	}
	if _, err := g.Metadata(ctx, "missing"); !errors.Is(err, errMailNotFound) {
		t.Fatalf("missing message err = %v", err)
	}
}

func TestComposioGmailRevoked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"error": "invalid_grant"}, "status": 401})
	}))
	defer srv.Close()
	g := &ComposioGmail{APIKey: "key", BaseURL: srv.URL, ConnectedAccountID: "ca_1"}
	if _, err := g.Address(context.Background()); !errors.Is(err, errMailUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
}
