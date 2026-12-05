package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// Authenticator is the slice of storage the auth middleware needs: resolve a
// presented secret to its key, and find or mint the machine actor that key acts
// as. Kept narrow so the middleware can be tested without a database.
type Authenticator interface {
	GetApiKeyBySecretHash(ctx context.Context, secretHash []byte) (storage.ApiKey, error)
	TouchApiKey(ctx context.Context, id string, at time.Time) error
	EnsureMachineActor(ctx context.Context, actorID, orgID, mode, displayName, apiKeyID string) (string, error)
}

type federatedResolver interface {
	ResolveFederatedPrincipal(ctx context.Context, provider, externalOrgID, externalUserID, organizationName, displayName, mode, apiVersion string) (storage.FederatedPrincipal, error)
}

// Auth establishes who is calling. It reads the bearer secret, resolves it to a
// key, and — on success — attaches the principal (organization, mode, key, and
// the machine actor acting on the key's behalf) for the rest of the chain.
//
// A missing or unknown secret is a flat authentication_required: we never say
// whether a secret was well-formed or which part failed, since that only helps
// someone guessing. A secret that resolves to a revoked key is called out
// specifically, because the caller holds a real credential that has been turned
// off and needs to know that, not that it was never valid.
func Auth(auth Authenticator, clock shadway.Clock, verifiers ...sessionauth.Verifier) Middleware {
	var federated sessionauth.Verifier
	if len(verifiers) > 0 {
		federated = verifiers[0]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := secrets.BearerToken(r.Header.Get("Authorization"))
			if token == "" {
				apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired,
					"No API key was provided. Send it as a bearer token in the Authorization header."))
				return
			}

			if !strings.HasPrefix(token, "sk_") {
				if federated == nil {
					apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired, "The bearer token is not valid."))
					return
				}
				identity, err := federated.Verify(r.Context(), token)
				if err != nil || identity.OrganizationID == "" || identity.UserID == "" || identity.SessionID == "" {
					apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired, "The Clerk session is not valid or has no active organization."))
					return
				}
				resolver, ok := auth.(federatedResolver)
				if !ok {
					apierror.Write(w, r, apierror.Internal(errors.New("auth: federated identity store is not configured")))
					return
				}
				mode, override, modeErr := sessionMode(identity, r.Header.Get(ModeHeader))
				if modeErr != nil {
					apierror.Write(w, r, modeErr)
					return
				}
				principal, err := resolver.ResolveFederatedPrincipal(r.Context(), "clerk", identity.OrganizationID, identity.UserID, identity.OrganizationName, identity.UserID, "live", service.CurrentAPIVersion)
				if errors.Is(err, storage.ErrAccessRequired) {
					apierror.Write(w, r, apierror.New(apierror.CodeAccessRequired, "Request access to Shadway before continuing."))
					return
				}
				if err != nil {
					apierror.Write(w, r, apierror.Internal(err))
					return
				}
				ctx := reqctx.WithPrincipal(r.Context(), reqctx.Principal{OrgID: principal.OrgID, Mode: mode, CredentialID: identity.SessionID, ActorID: principal.ActorID, HumanUserID: identity.UserID, BillingAdmin: sessionPermission(identity, "org:billing:manage"), RecipientAdmin: sessionPermission(identity, "org:recipients:manage"), OrgAdmin: identity.OrganizationRole == "org:admin",
					Builder: sessionPermission(identity, PermissionBuild), Publisher: sessionPermission(identity, PermissionPublish), ModeOverride: override})
				w.Header().Set(ModeHeader, mode)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			key, err := auth.GetApiKeyBySecretHash(r.Context(), secrets.Hash(token))
			if errors.Is(err, storage.ErrNotFound) {
				apierror.Write(w, r, apierror.New(apierror.CodeAuthenticationRequired,
					"The API key is not valid."))
				return
			}
			if err != nil {
				apierror.Write(w, r, apierror.Internal(err))
				return
			}
			if key.Status == "revoked" {
				apierror.Write(w, r, apierror.New(apierror.CodeApiKeyRevoked,
					"This API key has been revoked."))
				return
			}
			if err := auth.TouchApiKey(r.Context(), key.ID, clock.Now().UTC()); err != nil {
				apierror.Write(w, r, apierror.Internal(err))
				return
			}

			// An API key fixes its mode. A request asking for the other one is
			// refused rather than silently served in the key's mode.
			if requested := r.Header.Get(ModeHeader); requested != "" && requested != key.Mode {
				apierror.Write(w, r, apierror.New(apierror.CodeLivemodeMismatch,
					"This API key works in "+key.Mode+" mode only. Use a "+requested+" key instead of the "+ModeHeader+" header.").WithParam(ModeHeader))
				return
			}

			// Name the machine actor so the audit trail records who acted. Minting
			// is idempotent per key: the candidate id is used only the first time.
			actorID, err := auth.EnsureMachineActor(r.Context(), ids.New("act"), key.OrgID, key.Mode, key.Name, key.ID)
			if err != nil {
				apierror.Write(w, r, apierror.Internal(err))
				return
			}

			ctx := reqctx.WithPrincipal(r.Context(), reqctx.Principal{
				OrgID:        key.OrgID,
				Mode:         key.Mode,
				APIKeyID:     key.ID,
				CredentialID: key.ID,
				ActorID:      actorID,
			})
			w.Header().Set(ModeHeader, key.Mode)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// Only verified session claims confer administrative permissions. API keys have
// no corresponding fields and cannot turn a machine request into a purchase.
func sessionPermission(identity sessionauth.Identity, permission string) bool {
	if identity.UserID == "" || identity.SessionID == "" {
		return false
	}
	if identity.OrganizationRole == "org:admin" {
		return true
	}
	for _, granted := range identity.Permissions {
		if granted == permission {
			return true
		}
	}
	return false
}

// ModeHeader names the request header a signed-in builder sends to work in
// test mode, and the response header that states the mode every response was
// served in.
const ModeHeader = "Shadway-Mode"

// Custom Clerk permissions for building and publishing custom actions and
// automations.
const (
	PermissionBuild   = "org:build"
	PermissionPublish = "org:publish"
)

// sessionMode decides the mode a signed-in person's request runs in. Sessions
// are live unless the person asks for test mode, which only people who build
// or publish actions and automations may do: test mode is where they try
// their work against sandbox connections before promoting it. Anything but
// live or test is a malformed request.
func sessionMode(identity sessionauth.Identity, requested string) (mode string, override bool, err error) {
	switch requested {
	case "", "live":
		return "live", false, nil
	case "test":
		if !sessionPermission(identity, PermissionBuild) && !sessionPermission(identity, PermissionPublish) {
			return "", false, apierror.New(apierror.CodeAuthorityLimitExceeded,
				"Test mode is for people who build actions and automations in this workspace.").WithParam(ModeHeader)
		}
		return "test", true, nil
	default:
		return "", false, apierror.New(apierror.CodeInvalidParameter,
			"The "+ModeHeader+" header must be live or test.").WithParam(ModeHeader)
	}
}
