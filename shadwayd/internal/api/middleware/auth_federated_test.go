package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

type federatedStore struct {
	fakeAuth
	organizations map[string]string
}

func (s *federatedStore) ResolveFederatedPrincipal(_ context.Context, _, externalOrgID, externalUserID, _, _, _, _ string) (storage.FederatedPrincipal, error) {
	orgID := s.organizations[externalOrgID]
	return storage.FederatedPrincipal{OrgID: orgID, ActorID: "act_" + externalUserID}, nil
}

type tokenVerifier map[string]sessionauth.Identity

func (v tokenVerifier) Verify(_ context.Context, token string) (sessionauth.Identity, error) {
	return v[token], nil
}

func TestFederatedAuthSwitchingOrganizationSwitchesTenant(t *testing.T) {
	store := &federatedStore{organizations: map[string]string{"clerk_a": "org_shadway_a", "clerk_b": "org_shadway_b"}}
	verifier := tokenVerifier{
		"jwt-a": {OrganizationID: "clerk_a", UserID: "user_1", SessionID: "sess_1"},
		"jwt-b": {OrganizationID: "clerk_b", UserID: "user_1", SessionID: "sess_1"},
	}
	handler := Auth(store, stubClock{t: time.Unix(1_700_000_000, 0)}, verifier)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := reqctx.PrincipalFrom(r.Context())
		_, _ = w.Write([]byte(p.OrgID))
	}))

	call := func(token string) string {
		req := httptest.NewRequest(http.MethodGet, "/v1/organization", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	if a, b := call("jwt-a"), call("jwt-b"); a != "org_shadway_a" || b != "org_shadway_b" || a == b {
		t.Fatalf("organization switch resolved tenants %q and %q", a, b)
	}
}

func TestVerifiedSessionPermissions(t *testing.T) {
	cases := []struct {
		name, role                  string
		permissions                 []string
		wantBilling, wantRecipients bool
	}{
		{name: "member", role: "org:member"},
		{name: "administrator", role: "org:admin", wantBilling: true, wantRecipients: true},
		{name: "billing manager", role: "org:member", permissions: []string{"org:billing:manage"}, wantBilling: true},
		{name: "recipient manager", role: "org:member", permissions: []string{"org:recipients:manage"}, wantRecipients: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &federatedStore{organizations: map[string]string{"clerk_org": "org"}}
			verifier := tokenVerifier{"jwt": {OrganizationID: "clerk_org", UserID: "user", SessionID: "session", OrganizationRole: tc.role, Permissions: tc.permissions}}
			called := false
			h := Auth(store, stubClock{t: time.Now()}, verifier)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				p, _ := reqctx.PrincipalFrom(r.Context())
				if p.BillingAdmin != tc.wantBilling || p.RecipientAdmin != tc.wantRecipients || p.HumanUserID != "user" {
					t.Fatalf("principal=%+v", p)
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/v1/organization", nil)
			req.Header.Set("Authorization", "Bearer jwt")
			req.Header.Set("X-Billing-Admin", "true")
			h.ServeHTTP(httptest.NewRecorder(), req)
			if !called {
				t.Fatal("verified request did not reach handler")
			}
		})
	}
}

type pendingStore struct{ fakeAuth }

func (*pendingStore) ResolveFederatedPrincipal(context.Context, string, string, string, string, string, string, string) (storage.FederatedPrincipal, error) {
	return storage.FederatedPrincipal{}, storage.ErrAccessRequired
}
func TestClerkIdentityWithoutMembershipIsForbidden(t *testing.T) {
	handler := Auth(&pendingStore{}, stubClock{t: time.Now()}, tokenVerifier{"jwt": {OrganizationID: "clerk_org", UserID: "pending", SessionID: "session"}})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("pending user reached app") }))
	req := httptest.NewRequest(http.MethodGet, "/v1/organization", nil)
	req.Header.Set("Authorization", "Bearer jwt")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
