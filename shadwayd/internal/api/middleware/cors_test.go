package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
)

func TestCORS(t *testing.T) {
	const app = "https://app.example.com"
	// The inner handler stands in for Auth refusing a request with no token:
	// the browser can read the 401 only if CORS runs outside it.
	unauthorized := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired, "No API key was provided."))
	})
	handler := CORS([]string{app, "http://localhost:3000"})(unauthorized)

	cases := []struct {
		name         string
		method       string
		path         string
		origin       string
		preflight    bool
		wantStatus   int
		wantAllow    string
		wantExposure bool
	}{
		{name: "preflight from an allowed origin", method: http.MethodOptions, path: "/v1/threads", origin: app, preflight: true, wantStatus: http.StatusNoContent, wantAllow: app},
		{name: "error response stays readable", method: http.MethodPost, path: "/v1/threads", origin: app, wantStatus: http.StatusUnauthorized, wantAllow: app, wantExposure: true},
		{name: "local development origin", method: http.MethodGet, path: "/v1/threads", origin: "http://localhost:3000", wantStatus: http.StatusUnauthorized, wantAllow: "http://localhost:3000", wantExposure: true},
		{name: "unknown origin gets no grant", method: http.MethodGet, path: "/v1/threads", origin: "https://evil.example.com", wantStatus: http.StatusUnauthorized},
		{name: "unknown origin preflight", method: http.MethodOptions, path: "/v1/threads", origin: "https://evil.example.com", preflight: true, wantStatus: http.StatusNoContent},
		{name: "non-API path untouched", method: http.MethodGet, path: "/healthz", origin: app, wantStatus: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Origin", tc.origin)
			if tc.preflight {
				req.Header.Set("Access-Control-Request-Method", http.MethodPost)
				req.Header.Set("Access-Control-Request-Headers", "authorization, content-type, last-event-id")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			got := rec.Header()
			if allow := got.Get("Access-Control-Allow-Origin"); allow != tc.wantAllow {
				t.Fatalf("allow origin = %q, want %q", allow, tc.wantAllow)
			}
			if got.Get("Access-Control-Allow-Credentials") != "" {
				t.Fatal("credentials allowed; the API takes bearer tokens only")
			}
			if exposed := got.Get("Access-Control-Expose-Headers"); (exposed != "") != tc.wantExposure ||
				(tc.wantExposure && !strings.Contains(exposed, "Retry-After")) {
				t.Fatalf("expose headers = %q", exposed)
			}
			if tc.preflight && tc.wantAllow != "" {
				if !strings.Contains(got.Get("Access-Control-Allow-Headers"), "Last-Event-ID") ||
					!strings.Contains(got.Get("Access-Control-Allow-Methods"), "POST") {
					t.Fatalf("preflight grants = %v", got)
				}
			}
			if strings.HasPrefix(tc.path, "/v1/") && !strings.Contains(strings.Join(got.Values("Vary"), ","), "Origin") {
				t.Fatalf("Vary = %v, want Origin", got.Values("Vary"))
			}
		})
	}
}

func TestCORSWithoutOriginsIsPassThrough(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	req := httptest.NewRequest(http.MethodOptions, "/v1/threads", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec := httptest.NewRecorder()
	CORS(nil)(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("status = %d, headers = %v", rec.Code, rec.Header())
	}
}
