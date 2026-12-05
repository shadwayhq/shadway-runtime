package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeAuth is a hand-built Authenticator: one known key, resolved by the hash of
// its secret, and an actor minted deterministically so tests can assert it.
type fakeAuth struct {
	key        storage.ApiKey
	keyHash    []byte
	actorID    string
	getErr     error
	mintCalls  int
	touchCalls int
}

func (f *fakeAuth) TouchApiKey(context.Context, string, time.Time) error {
	f.touchCalls++
	return nil
}

func (f *fakeAuth) GetApiKeyBySecretHash(_ context.Context, hash []byte) (storage.ApiKey, error) {
	if f.getErr != nil {
		return storage.ApiKey{}, f.getErr
	}
	if secrets.Equal(hash, f.keyHash) {
		return f.key, nil
	}
	return storage.ApiKey{}, storage.ErrNotFound
}

func (f *fakeAuth) EnsureMachineActor(_ context.Context, actorID, _, _, _, _ string) (string, error) {
	f.mintCalls++
	if f.actorID != "" {
		return f.actorID, nil // an existing actor; the candidate id is ignored
	}
	return actorID, nil
}

func authProbe(t *testing.T, auth Authenticator, header string) (*httptest.ResponseRecorder, *reqctx.Principal) {
	t.Helper()
	var captured *reqctx.Principal
	handler := Auth(auth, stubClock{t: time.Unix(1_700_000_000, 0)})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := reqctx.PrincipalFrom(r.Context()); ok {
			captured = &p
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest("GET", "/v1/organization", nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, captured
}

func liveKey() *fakeAuth {
	secret := "sk_live_deadbeef"
	return &fakeAuth{
		key:     storage.ApiKey{ID: "ak_1", OrgID: "org_1", Mode: "live", Name: "prod", Status: "active"},
		keyHash: secrets.Hash(secret),
	}
}

func TestAuthPassesAndAttachesPrincipal(t *testing.T) {
	rec, p := authProbe(t, liveKey(), "Bearer sk_live_deadbeef")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}
	if p == nil {
		t.Fatal("no principal attached")
	}
	if p.OrgID != "org_1" || p.Mode != "live" || p.APIKeyID != "ak_1" || p.ActorID == "" {
		t.Errorf("principal = %+v", *p)
	}
}

func TestAuthMissingHeaderIsAuthenticationRequired(t *testing.T) {
	rec, _ := authProbe(t, liveKey(), "")
	assertErrorCode(t, rec, http.StatusUnauthorized, "authentication_required")
}

func TestAuthUnknownSecretIsAuthenticationRequired(t *testing.T) {
	rec, _ := authProbe(t, liveKey(), "Bearer sk_live_wrong")
	assertErrorCode(t, rec, http.StatusUnauthorized, "authentication_required")
}

func TestAuthRevokedKeyIsCalledOut(t *testing.T) {
	k := liveKey()
	k.key.Status = "revoked"
	rec, _ := authProbe(t, k, "Bearer sk_live_deadbeef")
	assertErrorCode(t, rec, http.StatusUnauthorized, "api_key_revoked")
}

func TestAuthNonBearerSchemeIsRejected(t *testing.T) {
	rec, _ := authProbe(t, liveKey(), "Basic abc123")
	assertErrorCode(t, rec, http.StatusUnauthorized, "authentication_required")
}

func assertErrorCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d", rec.Code, wantStatus)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("body not an error envelope: %v", err)
	}
	if env.Error.Code != wantCode {
		t.Errorf("code = %q, want %q", env.Error.Code, wantCode)
	}
}
