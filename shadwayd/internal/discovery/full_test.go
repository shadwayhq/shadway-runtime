package discovery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestGmailFullEmbedsInlineImages reads a reply whose signature logo is a
// separate attachment, as Outlook sends it, and expects the HTML to carry
// the logo itself instead of a cid: reference nothing can resolve.
func TestGmailFullEmbedsInlineImages(t *testing.T) {
	logo := []byte("\x89PNG fake logo")
	enc := func(b []byte) string { return base64.URLEncoding.EncodeToString(b) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req proxyRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data, "status": 200}) }
		switch {
		case strings.HasSuffix(req.Endpoint, "/messages/m1/attachments/att1"):
			reply(map[string]any{"data": enc(logo)})
		case strings.HasSuffix(req.Endpoint, "/messages/m1"):
			reply(map[string]any{"id": "m1", "payload": map[string]any{"mimeType": "multipart/related", "parts": []map[string]any{
				{"mimeType": "multipart/alternative", "parts": []map[string]any{
					{"mimeType": "text/plain", "body": map[string]any{"data": enc([]byte("hello\n\n[cid:logo1]\nAlex"))}},
					{"mimeType": "text/html", "body": map[string]any{"data": enc([]byte(`<p>hello</p><img src="cid:logo1">`))}},
				}},
				{"mimeType": "image/png", "headers": []map[string]string{{"name": "Content-ID", "value": "<logo1>"}},
					"body": map[string]any{"attachmentId": "att1", "size": len(logo)}},
			}}})
		default:
			http.Error(w, "unexpected "+req.Endpoint, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	g := &ComposioGmail{APIKey: "key", BaseURL: srv.URL, ConnectedAccountID: "ca_1"}
	got, err := g.Full(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.Text, "hello") {
		t.Errorf("text = %q", got.Text)
	}
	want := `<img src="data:image/png;base64,` + base64.StdEncoding.EncodeToString(logo) + `">`
	if !strings.Contains(got.HTML, want) {
		t.Errorf("html = %q, want the logo embedded", got.HTML)
	}
}
