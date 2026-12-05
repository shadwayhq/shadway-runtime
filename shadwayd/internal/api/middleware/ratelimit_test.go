package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// movableClock lets a test advance time so the soft limiter refills without a
// wall sleep.
type movableClock struct{ t time.Time }

func (c *movableClock) now() time.Time { return c.t }

// The pre-auth soft limiter admits a burst, then rejects with 429 and a
// Retry-After, then admits again once the clock advances enough to refill.
func TestPreAuthLimitBurstThenRefill(t *testing.T) {
	clk := &movableClock{t: time.Unix(1_700_000_000, 0)}
	// Burst 3, refill 1/sec.
	h := PreAuthLimit(SoftEdgeConfig{Burst: 3, RefillPerSec: 1, MaxKeys: 100}, clk.now)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))

	call := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/mandates", nil)
		req.RemoteAddr = "203.0.113.7:5000"
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < 3; i++ {
		if rec := call(); rec.Code != 200 {
			t.Fatalf("burst call %d: status %d, want 200", i, rec.Code)
		}
	}
	rec := call()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-burst status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 without a Retry-After header")
	}

	// Advance two seconds: two tokens refilled, so two more admit.
	clk.t = clk.t.Add(2 * time.Second)
	for i := 0; i < 2; i++ {
		if rec := call(); rec.Code != 200 {
			t.Fatalf("post-refill call %d: status %d, want 200", i, rec.Code)
		}
	}
}

// A different client IP is a different bucket, so one flooding client never
// starves another.
func TestPreAuthLimitIsolatesClients(t *testing.T) {
	clk := &movableClock{t: time.Unix(1_700_000_000, 0)}
	h := PreAuthLimit(SoftEdgeConfig{Burst: 1, RefillPerSec: 1, MaxKeys: 100}, clk.now)(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))

	call := func(ip string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/mandates", nil)
		req.RemoteAddr = ip + ":5000"
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := call("203.0.113.7"); code != 200 {
		t.Fatalf("first client first call = %d, want 200", code)
	}
	if code := call("203.0.113.7"); code != 429 {
		t.Fatalf("first client second call = %d, want 429", code)
	}
	if code := call("198.51.100.9"); code != 200 {
		t.Fatalf("second client first call = %d, want 200; a flood leaked across clients", code)
	}
}

// fakeAdmitter scripts the edge decision so OrgLimit can be tested without a
// database.
type fakeAdmitter struct {
	dec admission.Decision
	err error
}

func (f fakeAdmitter) AdmitEdge(context.Context, admission.Request) (admission.Decision, error) {
	return f.dec, f.err
}

func withPrincipal(r *http.Request) *http.Request {
	return r.WithContext(reqctx.WithPrincipal(r.Context(), reqctx.Principal{
		OrgID: "org_acme", Mode: "test", APIKeyID: "key_1", ActorID: "act_1",
	}))
}

func TestOrgLimit(t *testing.T) {
	now := func() time.Time { return time.Unix(1_700_000_000, 0) }
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

	t.Run("allow passes through", func(t *testing.T) {
		h := OrgLimit(fakeAdmitter{dec: admission.Decision{Verdict: admission.VerdictAllow}}, discardLogger(), now)(next)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withPrincipal(httptest.NewRequest("POST", "/v1/mandates", nil)))
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})

	t.Run("defer becomes 429 with Retry-After", func(t *testing.T) {
		dec := admission.Decision{Verdict: admission.VerdictDefer, Code: "rate_limited", RetryAt: now().Add(5 * time.Second)}
		h := OrgLimit(fakeAdmitter{dec: dec}, discardLogger(), now)(next)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withPrincipal(httptest.NewRequest("POST", "/v1/mandates", nil)))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Errorf("Retry-After = %q, want 5", got)
		}
	})

	t.Run("missing principal fails closed", func(t *testing.T) {
		h := OrgLimit(fakeAdmitter{dec: admission.Decision{Verdict: admission.VerdictAllow}}, discardLogger(), now)(next)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/mandates", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("store error fails open", func(t *testing.T) {
		h := OrgLimit(fakeAdmitter{err: context.DeadlineExceeded}, discardLogger(), now)(next)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withPrincipal(httptest.NewRequest("POST", "/v1/mandates", nil)))
		if rec.Code != 200 {
			t.Fatalf("status = %d, want 200 (fail open)", rec.Code)
		}
	})
}

func TestPlanAdmissionFailureDoesNotDispatch(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })
	h := OrgLimit(fakeAdmitter{err: admission.ErrPlanAdmissionUnavailable}, discardLogger(), time.Now)(next)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withPrincipal(httptest.NewRequest("POST", "/v1/mandates", nil)))
	if called || rec.Code != http.StatusInternalServerError || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("called=%v status=%d retry=%s", called, rec.Code, rec.Header().Get("Retry-After"))
	}
}
