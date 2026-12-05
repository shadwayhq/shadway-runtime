package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// TestSessionTestMode proves a signed-in person works in live mode unless they
// ask for test mode, and that only builders and publishers may ask. The mode
// served is stated on every response.
func TestSessionTestMode(t *testing.T) {
	cases := []struct {
		name          string
		role          string
		permissions   []string
		header        string
		wantStatus    int
		wantMode      string
		wantBuilder   bool
		wantPublisher bool
	}{
		{name: "default is live", role: "org:member", wantStatus: http.StatusNoContent, wantMode: "live"},
		{name: "explicit live", role: "org:member", header: "live", wantStatus: http.StatusNoContent, wantMode: "live"},
		{name: "member cannot use test", role: "org:member", header: "test", wantStatus: http.StatusForbidden},
		{name: "builder uses test", role: "org:member", permissions: []string{PermissionBuild}, header: "test", wantStatus: http.StatusNoContent, wantMode: "test", wantBuilder: true},
		{name: "publisher uses test", role: "org:member", permissions: []string{PermissionPublish}, header: "test", wantStatus: http.StatusNoContent, wantMode: "test", wantPublisher: true},
		{name: "admin uses test", role: "org:admin", header: "test", wantStatus: http.StatusNoContent, wantMode: "test", wantBuilder: true, wantPublisher: true},
		{name: "unknown mode", role: "org:admin", header: "sandbox", wantStatus: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &federatedStore{organizations: map[string]string{"clerk_org": "org"}}
			verifier := tokenVerifier{"jwt": {OrganizationID: "clerk_org", UserID: "user", SessionID: "session", OrganizationRole: tc.role, Permissions: tc.permissions}}
			var got reqctx.Principal
			h := Auth(store, stubClock{t: time.Now()}, verifier)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got, _ = reqctx.PrincipalFrom(r.Context())
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
			req.Header.Set("Authorization", "Bearer jwt")
			if tc.header != "" {
				req.Header.Set(ModeHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusNoContent {
				return
			}
			if got.Mode != tc.wantMode || rec.Header().Get(ModeHeader) != tc.wantMode {
				t.Errorf("mode = %q, header %q, want %q", got.Mode, rec.Header().Get(ModeHeader), tc.wantMode)
			}
			if got.ModeOverride != (tc.wantMode == "test") {
				t.Errorf("ModeOverride = %v", got.ModeOverride)
			}
			if got.Builder != tc.wantBuilder || got.Publisher != tc.wantPublisher {
				t.Errorf("builder/publisher = %v/%v, want %v/%v", got.Builder, got.Publisher, tc.wantBuilder, tc.wantPublisher)
			}
		})
	}
}

// TestAPIKeyModeHeader proves a key's mode is fixed: asking for the other mode
// is refused, asking for its own is accepted, and the response states it.
func TestAPIKeyModeHeader(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		wantStatus int
	}{
		{"no header", "", http.StatusNoContent},
		{"matching", "live", http.StatusNoContent},
		{"mismatched", "test", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := Auth(liveKey(), stubClock{t: time.Now()})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
			req.Header.Set("Authorization", "Bearer sk_live_deadbeef")
			if tc.header != "" {
				req.Header.Set(ModeHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusNoContent && rec.Header().Get(ModeHeader) != "live" {
				t.Errorf("mode header = %q, want live", rec.Header().Get(ModeHeader))
			}
		})
	}
}

var _ sessionauth.Verifier = tokenVerifier{}
