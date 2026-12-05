package admission

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

type fakeStore struct {
	Store
	email, reason                string
	requested, approved, revoked bool
	limit                        bool
}

func (s *fakeStore) RequestAccess(_ context.Context, email, reason, bucket string) error {
	s.requested = true
	s.email = email
	s.reason = reason
	if s.limit {
		return storage.ErrRateLimited
	}
	return nil
}
func (s *fakeStore) AdmissionOrganization(context.Context, string, string) (string, error) {
	return "", nil
}
func (s *fakeStore) LookupInvitation(context.Context, []byte) (storage.Invitation, error) {
	return storage.Invitation{ID: "inv_1", Email: "jane@example.com", ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (s *fakeStore) CreateInvitation(_ context.Context, _ string, hash []byte) (storage.Invitation, error) {
	s.approved = true
	if len(hash) != 32 {
		panic("raw token persisted")
	}
	return storage.Invitation{ID: "inv_1", Email: "jane@example.com"}, nil
}
func (s *fakeStore) RevokeInvitation(context.Context, string) error { s.revoked = true; return nil }

type fakeVerifier struct{}

func (fakeVerifier) VerifyIdentity(_ context.Context, token string) (sessionauth.Identity, error) {
	if token == "admin" || token == "user" {
		return sessionauth.Identity{UserID: token}, nil
	}
	return sessionauth.Identity{}, errors.New("invalid")
}
func fixture(store *fakeStore) *Handler {
	return &Handler{Store: store, Sessions: fakeVerifier{}, Email: func(context.Context, string) (string, error) { return "jane@example.com", nil }, Config: Config{ProxyKey: "proxy-key", Mode: "invite_only", Admins: []string{"admin"}, SiteURL: "https://shadway.com"}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}
func request(h *Handler, method, path, body, token string, key bool) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	h.Register(mux)
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if key {
		r.Header.Set("X-Shadway-Admission-Key", "proxy-key")
	}
	r.Header.Set("X-Shadway-Client-IP", "192.0.2.1")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}
func TestPublicRequestConstraints(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		key        bool
		status     int
		stored     bool
	}{
		{"normalizes", `{"email":" Jane@Example.com ","reason":"Supplier onboarding"}`, true, 202, true},
		{"missing proxy", `{"email":"jane@example.com","reason":"x"}`, false, 403, false},
		{"honeypot", `{"website":"spam","email":"jane@example.com","reason":"x"}`, true, 202, false},
		{"empty reason", `{"email":"jane@example.com","reason":" "}`, true, 400, false},
		{"invalid email", `{"email":"not-email","reason":"x"}`, true, 400, false},
		{"extra field", `{"email":"jane@example.com","reason":"x","status":"invited"}`, true, 400, false},
		{"extra object", `{"email":"jane@example.com","reason":"x"}{}`, true, 400, false},
		{"large body", `{"email":"jane@example.com","reason":"` + strings.Repeat("x", 9000) + `"}`, true, 400, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &fakeStore{}
			w := request(fixture(s), "POST", "/v1/access-requests", tt.body, "", tt.key)
			if w.Code != tt.status || s.requested != tt.stored {
				t.Fatalf("status %d body %s stored %v", w.Code, w.Body, s.requested)
			}
			if tt.stored && s.email != "jane@example.com" {
				t.Fatal(s.email)
			}
		})
	}
	s := &fakeStore{limit: true}
	w := request(fixture(s), "POST", "/v1/access-requests", `{"email":"a@example.com","reason":"x"}`, "", true)
	if w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal(w)
	}
}
func TestAdminAuthorizationAndEmailFailure(t *testing.T) {
	for _, token := range []string{"", "user"} {
		s := &fakeStore{}
		h := fixture(s)
		w := request(h, "POST", "/v1/admin/access-requests/ar_1/approve", `{}`, token, true)
		if w.Code != 401 && w.Code != 403 {
			t.Fatal(w.Code)
		}
		if s.approved {
			t.Fatal("unauthorized approval")
		}
	}
	s := &fakeStore{}
	h := fixture(s)
	h.Send = func(_ context.Context, _ storage.Invitation, link string) error {
		if !strings.HasPrefix(link, "https://shadway.com/invite#") {
			t.Fatal(link)
		}
		return errors.New("email unavailable")
	}
	w := request(h, "POST", "/v1/admin/access-requests/ar_1/approve", `{}`, "admin", true)
	if w.Code != 502 || !s.revoked {
		t.Fatalf("status %d revoked %v", w.Code, s.revoked)
	}
}
func TestEligibilityBeforeOrganizationCreation(t *testing.T) {
	for _, tt := range []struct {
		name, mode, email, token string
		status                   int
	}{
		{"pending", "invite_only", "jane@example.com", "", 403},
		{"wrong email", "invite_only", "other@example.com", strings.Repeat("a", 43), 403},
		{"invited", "invite_only", "jane@example.com", strings.Repeat("a", 43), 409},
		{"open", "open", "jane@example.com", "", 409},
		{"disabled", "disabled", "jane@example.com", strings.Repeat("a", 43), 403},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := fixture(&fakeStore{})
			h.Config.Mode = tt.mode
			h.Email = func(context.Context, string) (string, error) { return tt.email, nil }
			body, _ := json.Marshal(map[string]string{"token": tt.token})
			w := request(h, "POST", "/v1/admission/complete", string(body), "user", true)
			if w.Code != tt.status {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

type admitStore struct {
	fakeStore
	grants storage.AdmissionGrants
}

func (s *admitStore) Admit(_ context.Context, _ sessionauth.Identity, _, _ string, _ []byte, _, _ string, grants storage.AdmissionGrants) (storage.FederatedPrincipal, error) {
	s.grants = grants
	return storage.FederatedPrincipal{OrgID: "org_1", ActorID: "act_1"}, nil
}

type orgVerifier struct{}

func (orgVerifier) VerifyIdentity(context.Context, string) (sessionauth.Identity, error) {
	return sessionauth.Identity{UserID: "user", OrganizationID: "clerk_org", OrganizationRole: "org:admin"}, nil
}

// A member of an already-admitted Clerk org must reach Store.Admit, which
// owns the join decision, whatever the registration mode.
func TestCompletionReachesAdmitWhenRegistrationDisabled(t *testing.T) {
	s := &admitStore{}
	h := fixture(&s.fakeStore)
	h.Store = s
	h.Sessions = orgVerifier{}
	h.Config.Mode = "disabled"
	w := request(h, "POST", "/v1/admission/complete", `{}`, "user", true)
	if w.Code != 200 || s.grants.RecipientEmail == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestCompletionPassesAdmissionGrants(t *testing.T) {
	s := &admitStore{}
	h := fixture(&s.fakeStore)
	h.Store = s
	h.Sessions = orgVerifier{}
	h.Config.Mode = "open"
	h.Config.DefaultPlan = billingplan.Sandbox
	h.Config.Addons = []string{"mailbox"}
	var synced string
	h.SyncCatalog = func(_ context.Context, orgID string) error { synced = orgID; return nil }
	w := request(h, "POST", "/v1/admission/complete", `{}`, "user", true)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want := storage.AdmissionGrants{RecipientEmail: "jane@example.com", Plan: billingplan.Sandbox, Addons: []string{"mailbox"}}
	if !reflect.DeepEqual(s.grants, want) || synced != "org_1" {
		t.Fatalf("grants=%+v synced=%q", s.grants, synced)
	}
}
