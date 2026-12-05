package composio_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// TestSendUploadsThenAttaches proves a send with a file asks for an upload
// slot, puts the bytes there without the API key, and names the stored key
// in the tool's attachment argument.
func TestSendUploadsThenAttaches(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var uploaded []byte
	var putKey string
	var toolArgs map[string]any
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/files/upload/request":
			var req map[string]string
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["toolkit_slug"] != "gmail" || req["tool_slug"] != "GMAIL_SEND_EMAIL" || req["filename"] != "code.pdf" || req["md5"] == "" {
				http.Error(w, "bad upload request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"key": "uploads/code.pdf", "new_presigned_url": srv.URL + "/slot"})
		case r.Method == http.MethodPut && r.URL.Path == "/slot":
			mu.Lock()
			uploaded, _ = io.ReadAll(r.Body)
			putKey = r.Header.Get("x-api-key")
			mu.Unlock()
		case strings.HasPrefix(r.URL.Path, "/tools/execute/"):
			var body struct {
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			toolArgs = body.Arguments
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"successful": true, "data": map[string]any{"id": "m1", "threadId": "t1"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := composio.NewClient(composio.Config{APIKey: "sk_test_key", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	gmail := composio.Mailers(c)[composio.ToolkitGmail]
	_, err = gmail.Send(context.Background(), mail.Account{Toolkit: "gmail", UserID: "u", ConnectionID: "ca_1"}, mail.Outgoing{
		To: []string{"greta@northwind.com"}, Subject: "Code", BodyText: "Attached.",
		Files: []mail.File{{Name: "code.pdf", MediaType: "application/pdf", Content: []byte("%PDF-1.7")}},
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if string(uploaded) != "%PDF-1.7" || putKey != "" {
		t.Fatalf("upload = %q with key %q; want the bytes and no API key", uploaded, putKey)
	}
	att, _ := toolArgs["attachment"].(map[string]any)
	if att["s3key"] != "uploads/code.pdf" || att["name"] != "code.pdf" || att["mimetype"] != "application/pdf" {
		t.Fatalf("attachment arg = %v", toolArgs["attachment"])
	}
}

func TestFailedUploadIsAnAttachmentError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = composio.Mailers(c)[composio.ToolkitGmail].Send(context.Background(), mail.Account{Toolkit: "gmail", UserID: "u", ConnectionID: "c"}, mail.Outgoing{
		To: []string{"a@x.com"}, Files: []mail.File{{Name: "a.txt", Content: []byte("a")}},
	})
	if !errors.Is(err, mail.ErrAttachment) {
		t.Fatalf("err = %v, want mail.ErrAttachment", err)
	}
}
