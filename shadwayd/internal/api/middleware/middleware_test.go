package middleware

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type stubClock struct{ t time.Time }

func (c stubClock) Now() time.Time { return c.t }

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Chain must run links in the order given: outermost first. We record each
// link's entry and assert the sequence, so a future refactor cannot silently
// reverse the chain and, say, run auth after the handler.
func TestChainRunsOutermostFirst(t *testing.T) {
	var order []string
	mark := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	handler := Chain(mark("a"), mark("b"), mark("c"))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		order = append(order, "handler")
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	if got := strings.Join(order, ","); got != "a,b,c,handler" {
		t.Fatalf("order = %q, want a,b,c,handler", got)
	}
}

// A panic in the handler must become the standard error envelope with the
// request id set — never a dropped connection.
func TestRecoverRendersEnvelopeWithRequestID(t *testing.T) {
	chain := Chain(RequestID(), Recover(discardLogger()))
	handler := chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/anything", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var env struct {
		Error struct {
			Type      string `json:"type"`
			RequestId string `json:"request_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("body not an error envelope: %v", err)
	}
	if env.Error.Type != "api_error" {
		t.Errorf("type = %q, want api_error", env.Error.Type)
	}
	if !strings.HasPrefix(env.Error.RequestId, "req_") {
		t.Errorf("request_id = %q, want a req_ id", env.Error.RequestId)
	}
	if hdr := rec.Header().Get("Shadway-Request-Id"); !strings.HasPrefix(hdr, "req_") {
		t.Errorf("Shadway-Request-Id header = %q", hdr)
	}
}

// net/http's ErrAbortHandler is an intentional abort, not a bug, and must pass
// through Recover untouched so the server aborts the connection as designed.
func TestRecoverRepanicsAbortHandler(t *testing.T) {
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want ErrAbortHandler to propagate", v)
		}
	}()
	handler := Recover(discardLogger())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
}

// Logging wraps the response writer; that wrapper must not hide the underlying
// writer's Flush, or the event stream could never push a byte. We assert the
// handler can still obtain a working ResponseController through the wrapper.
func TestLoggingPreservesFlush(t *testing.T) {
	logger := discardLogger()
	clock := stubClock{t: time.Unix(0, 0)}
	var flushed bool
	handler := Logging(logger, clock)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if err := http.NewResponseController(w).Flush(); err == nil {
			flushed = true
		}
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	if !flushed {
		t.Fatal("Flush did not reach the underlying writer through the wrapper")
	}
}

// The recorder must report the status the handler actually wrote, and default to
// 200 when the handler writes a body without an explicit status.
func TestStatusRecorderDefaultsTo200(t *testing.T) {
	rec := newStatusRecorder(httptest.NewRecorder())
	_, _ = rec.Write([]byte("hi"))
	if rec.status != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.status)
	}
	if rec.bytes != 2 {
		t.Errorf("bytes = %d, want 2", rec.bytes)
	}
}
