package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type versionOrgReader struct {
	org storage.Organization
	err error
}

func (r versionOrgReader) GetOrganization(context.Context, string) (storage.Organization, error) {
	return r.org, r.err
}

func versionRequest(version string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/organization", nil)
	if version != "" {
		req.Header.Set("Shadway-Version", version)
	}
	ctx := reqctx.WithPrincipal(req.Context(), reqctx.Principal{OrgID: "org_1", Mode: "live"})
	return req.WithContext(ctx)
}

func TestAPIVersionUsesOrganizationDefaultAndPublishesResolution(t *testing.T) {
	called := false
	h := APIVersion(versionOrgReader{org: storage.Organization{DefaultAPIVersion: service.CurrentAPIVersion}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if got := reqctx.APIVersion(r.Context()); got != service.CurrentAPIVersion {
			t.Fatalf("resolved version = %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, versionRequest(""))
	if rec.Code != http.StatusNoContent || !called {
		t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
	}
	if got := rec.Header().Get("Shadway-Version"); got != service.CurrentAPIVersion {
		t.Fatalf("response Shadway-Version = %q", got)
	}
}

func TestAPIVersionRejectsUnsupportedVersionBeforeHandler(t *testing.T) {
	called := false
	h := APIVersion(versionOrgReader{})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, versionRequest("1900-01-01"))
	if rec.Code != http.StatusBadRequest || called {
		t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
	}
}
