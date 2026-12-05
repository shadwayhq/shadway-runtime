package composio_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
)

func newClient(t *testing.T, srv *composiotest.Server) *composio.Client {
	t.Helper()
	c, err := composio.NewClient(composio.Config{APIKey: "sk_test_key", BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestExecuteToolShapesTheRequest(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	defer srv.Close()
	c := newClient(t, srv)

	srv.Respond("GMAIL_SEND_EMAIL", map[string]any{"id": "m1", "threadId": "t1"})
	resp, err := c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{
		UserID:             "user-1",
		ConnectedAccountID: "ca_1",
		Version:            c.Version(composio.ToolkitGmail),
		Arguments:          map[string]any{"recipient_email": "a@x.com"},
	})
	if err != nil {
		t.Fatalf("ExecuteTool: %v", err)
	}
	if !resp.Successful || resp.Data["id"] != "m1" {
		t.Fatalf("response = %+v", resp)
	}

	calls := srv.ExecuteCalls("GMAIL_SEND_EMAIL")
	if len(calls) != 1 {
		t.Fatalf("recorded calls = %d, want 1", len(calls))
	}
	got := calls[0].Request
	if got.UserID != "user-1" || got.ConnectedAccountID != "ca_1" {
		t.Errorf("identity fields = %+v", got)
	}
	if got.Version == "" || got.Version != c.Version(composio.ToolkitGmail) {
		t.Errorf("version %q not pinned", got.Version)
	}
	if got.Arguments["recipient_email"] != "a@x.com" {
		t.Errorf("arguments = %+v", got.Arguments)
	}
}

func TestExecuteToolFailureTaxonomy(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	defer srv.Close()
	c := newClient(t, srv)

	// 4xx: definitive — the effect certainly did not happen.
	srv.FailNext("GMAIL_SEND_EMAIL", http.StatusUnprocessableEntity)
	_, err := c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{})
	var httpErr *composio.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnprocessableEntity {
		t.Fatalf("4xx error = %v", err)
	}
	if composio.IsIndeterminate(err) {
		t.Error("a 4xx must be definitive, not indeterminate")
	}

	// 5xx: the server may have acted before failing — indeterminate.
	srv.FailNext("GMAIL_SEND_EMAIL", http.StatusBadGateway)
	_, err = c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{})
	if !composio.IsIndeterminate(err) {
		t.Errorf("a 5xx must be indeterminate, got %v", err)
	}

	// Transport failure: indeterminate.
	dead, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = dead.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{})
	if err == nil || !composio.IsIndeterminate(err) {
		t.Errorf("transport failure must be indeterminate, got %v", err)
	}

	// successful=false round trip: not a Go error; a definitive vendor failure.
	srv.RespondUnsuccessful("GMAIL_REPLY_TO_THREAD")
	resp, err := c.ExecuteTool(context.Background(), "GMAIL_REPLY_TO_THREAD", composio.ExecuteRequest{})
	if err != nil {
		t.Fatalf("unsuccessful round-trip errored: %v", err)
	}
	if resp.Successful || resp.ErrorText() == "" {
		t.Fatalf("response = %+v, want successful=false with error text", resp)
	}
}

// TestAPIKeyStaysOutOfErrors: failure paths carry status and body, never the
// key — errors get logged, and logs must never hold credentials.
func TestAPIKeyStaysOutOfErrors(t *testing.T) {
	t.Parallel()
	const key = "sk_live_super_secret"

	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream exploded", http.StatusBadGateway)
	}))
	defer echo.Close()

	c, err := composio.NewClient(composio.Config{APIKey: key, BaseURL: echo.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), key) {
		t.Fatalf("error string leaks the api key: %v", err)
	}
}

func TestClientBoundsRequestAndResponseBodies(t *testing.T) {
	t.Parallel()

	t.Run("oversized request is refused before dispatch", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()
		c, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{
			Arguments: map[string]any{"body": strings.Repeat("x", 1<<20)},
		})
		if !errors.Is(err, composio.ErrRequestTooLarge) {
			t.Fatalf("oversized request error = %v", err)
		}
		if composio.IsIndeterminate(err) {
			t.Fatal("a locally rejected request cannot be effect-unknown")
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("oversized request reached backend %d time(s)", got)
		}
	})

	t.Run("oversized success response is bounded and indeterminate", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"successful":true,"data":{"blob":"`)
			_, _ = io.WriteString(w, strings.Repeat("x", 9<<20))
			_, _ = io.WriteString(w, `"}}`)
		}))
		defer srv.Close()
		c, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.ExecuteTool(context.Background(), "GMAIL_SEND_EMAIL", composio.ExecuteRequest{})
		if err == nil || !composio.IsIndeterminate(err) {
			t.Fatalf("oversized response error = %v, want indeterminate", err)
		}
	})
}

func TestNewClientValidation(t *testing.T) {
	t.Parallel()
	if _, err := composio.NewClient(composio.Config{}); err == nil {
		t.Fatal("NewClient accepted an empty api key")
	}
	c, err := composio.NewClient(composio.Config{
		APIKey:          "k",
		ToolkitVersions: map[string]string{composio.ToolkitGmail: "20990101_00"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Version(composio.ToolkitGmail); got != "20990101_00" {
		t.Errorf("version override not applied: %q", got)
	}
	if got := c.Version(composio.ToolkitOutlook); got == "" {
		t.Error("default outlook version missing")
	}
}
