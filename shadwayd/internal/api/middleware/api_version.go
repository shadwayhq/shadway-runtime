package middleware

import (
	"context"
	"errors"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type organizationReader interface {
	GetOrganization(context.Context, string) (storage.Organization, error)
}

// APIVersion resolves the contract version before request decoding and
// idempotency. Omitted headers use the organization's durable default; unknown
// versions fail closed instead of silently behaving like the current contract.
func APIVersion(store organizationReader) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := reqctx.PrincipalFrom(r.Context())
			if !ok {
				apierror.Write(w, r, apierror.Internal(errors.New("api version: no authenticated principal")))
				return
			}
			version := r.Header.Get("Shadway-Version")
			if version == "" {
				org, err := store.GetOrganization(r.Context(), principal.OrgID)
				if err != nil {
					apierror.Write(w, r, apierror.Internal(err))
					return
				}
				version = org.DefaultAPIVersion
			}
			if version != service.CurrentAPIVersion {
				apierror.Write(w, r, apierror.New(apierror.CodeInvalidParameter,
					"The requested Shadway-Version is not supported.").WithParam("Shadway-Version"))
				return
			}
			w.Header().Set("Shadway-Version", version)
			ctx := reqctx.WithAPIVersion(r.Context(), version)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
