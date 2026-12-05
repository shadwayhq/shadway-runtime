// Package admission is the temporary launch gate around permanent app identity.
package admission

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

type IdentityVerifier interface {
	VerifyIdentity(context.Context, string) (sessionauth.Identity, error)
}
type Store interface {
	RequestAccess(context.Context, string, string, string) error
	ListAccessRequests(context.Context, time.Time) ([]storage.AccessRequest, error)
	IgnoreAccessRequest(context.Context, string) error
	CreateInvitation(context.Context, string, []byte) (storage.Invitation, error)
	InvitationSent(context.Context, string) error
	RevokeInvitation(context.Context, string) error
	LookupInvitation(context.Context, []byte) (storage.Invitation, error)
	Admit(context.Context, sessionauth.Identity, string, string, []byte, string, string, storage.AdmissionGrants) (storage.FederatedPrincipal, error)
	AdmissionOrganization(context.Context, string, string) (string, error)
}
type Config struct {
	Mode, SiteURL, ProxyKey string
	Admins                  []string
	// DefaultPlan is activated for every new workspace. Empty activates none,
	// which leaves Sandbox-gated email and phone dispatch closed.
	DefaultPlan billingplan.Name
	// Addons are granted to every workspace that has never held them.
	Addons []string
}
type Handler struct {
	Store    Store
	Sessions IdentityVerifier
	Email    func(context.Context, string) (string, error)
	// Name reads the person's name from Clerk. It is optional: without it, or
	// when it fails, people are shown by their email.
	Name   func(context.Context, string) (string, error)
	Send   func(context.Context, storage.Invitation, string) error
	Config Config
	Logger *slog.Logger
	// SyncCatalog installs the managed capabilities a granted add-on runs
	// through. It is idempotent and optional.
	SyncCatalog func(ctx context.Context, orgID string) error
	// OnAdmitted runs once a workspace is admitted, for grants that provision
	// a resource (Shadway's sending address). Optional; it logs its own
	// failures and never undoes the admission.
	OnAdmitted func(ctx context.Context, orgID string)
}

func (h *Handler) Register(mux *http.ServeMux) {
	for _, pattern := range []string{"GET /v1/admission/config", "GET /v1/admission/session", "POST /v1/admission/complete", "POST /v1/access-requests", "GET /v1/admin/access-requests", "POST /v1/admin/access-requests/{id}/approve", "POST /v1/admin/access-requests/{id}/ignore", "POST /v1/invitations/lookup"} {
		mux.Handle(pattern, h)
	}
}
func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, status int, code, message string) {
	reply(w, status, map[string]string{"code": code, "message": message})
}
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "invalid_request", "Check the form and try again.")
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "invalid_request", "Expected one request.")
		return false
	}
	return true
}
func tokenHash(token string) []byte { sum := sha256.Sum256([]byte(token)); return sum[:] }
func normalizeEmail(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	parsed, err := mail.ParseAddress(value)
	return value, err == nil && parsed.Address == value && len(value) <= 254 && strings.Contains(strings.Split(value, "@")[1], ".")
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if h.Config.ProxyKey == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Shadway-Admission-Key")), []byte(h.Config.ProxyKey)) != 1 {
		fail(w, 403, "forbidden", "Access denied.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	if r.URL.Path == "/v1/admission/config" {
		reply(w, 200, map[string]string{"registration_mode": h.Config.Mode})
		return
	}
	if r.URL.Path == "/v1/access-requests" {
		if h.Config.Mode == "disabled" {
			fail(w, 403, "registration_disabled", "New registrations are paused.")
			return
		}
		var body struct {
			Email   string `json:"email"`
			Reason  string `json:"reason"`
			Website string `json:"website"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.Website != "" {
			reply(w, 202, map[string]bool{"ok": true})
			return
		}
		email, valid := normalizeEmail(body.Email)
		reason := strings.TrimSpace(body.Reason)
		if !valid || len(reason) < 1 || len(reason) > 2000 {
			fail(w, 400, "invalid_request", "Enter a valid email and a reason of up to 2,000 characters.")
			return
		}
		ip := r.Header.Get("X-Shadway-Client-IP")
		if ip == "" {
			fail(w, 400, "invalid_request", "Missing client address.")
			return
		}
		hash := sha256.Sum256([]byte(ip + time.Now().UTC().Format("2006-01-02T15")))
		if err := h.Store.RequestAccess(ctx, email, reason, hex.EncodeToString(hash[:])); err != nil {
			h.failure(w, err)
			return
		}
		h.Logger.Info("access_request.received", "email_domain", strings.Split(email, "@")[1])
		reply(w, 202, map[string]bool{"ok": true})
		return
	}
	if r.URL.Path == "/v1/invitations/lookup" {
		var body struct {
			Token string `json:"token"`
		}
		if !decode(w, r, &body) {
			return
		}
		if len(body.Token) != 43 {
			h.failure(w, storage.ErrInvitationInvalid)
			return
		}
		inv, err := h.Store.LookupInvitation(ctx, tokenHash(body.Token))
		if err != nil {
			h.failure(w, err)
			return
		}
		reply(w, 200, inv)
		return
	}
	if h.Sessions == nil {
		fail(w, 503, "unavailable", "Sign-in is temporarily unavailable.")
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	identity, err := h.Sessions.VerifyIdentity(ctx, bearer)
	if err != nil {
		fail(w, 401, "sign_in_required", "Sign in to continue.")
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/admin/") {
		admin := false
		for _, id := range h.Config.Admins {
			if id == identity.UserID {
				admin = true
			}
		}
		if !admin {
			fail(w, 403, "forbidden", "Administrator access is required.")
			return
		}
		if r.Method == http.MethodGet {
			before := time.Now().Add(time.Second)
			if cursor := r.URL.Query().Get("before"); cursor != "" {
				before, err = time.Parse(time.RFC3339Nano, cursor)
				if err != nil {
					fail(w, 400, "invalid_cursor", "Invalid page cursor.")
					return
				}
			}
			rows, err := h.Store.ListAccessRequests(ctx, before)
			if err != nil {
				h.failure(w, err)
				return
			}
			reply(w, 200, rows)
			return
		}
		id := r.PathValue("id")
		if strings.HasSuffix(r.URL.Path, "/ignore") {
			if err = h.Store.IgnoreAccessRequest(ctx, id); err != nil {
				h.failure(w, err)
				return
			}
			h.Logger.Info("access_request.ignored", "request_id", id)
			reply(w, 200, map[string]bool{"ok": true})
			return
		}
		if h.Send == nil {
			fail(w, 503, "email_unavailable", "Invitation email is not configured.")
			return
		}
		bytes := make([]byte, 32)
		if _, err = rand.Read(bytes); err != nil {
			h.failure(w, err)
			return
		}
		token := base64.RawURLEncoding.EncodeToString(bytes)
		inv, err := h.Store.CreateInvitation(ctx, id, tokenHash(token))
		if err != nil {
			h.failure(w, err)
			return
		}
		// Fragment keeps the token out of access logs and Referer headers.
		if err = h.Send(ctx, inv, strings.TrimRight(h.Config.SiteURL, "/")+"/invite#"+token); err != nil {
			_ = h.Store.RevokeInvitation(ctx, inv.ID)
			h.Logger.Error("invitation.send_failed", "invitation_id", inv.ID)
			fail(w, 502, "email_failed", "Email could not be sent. Try Invite again.")
			return
		}
		if err = h.Store.InvitationSent(ctx, inv.ID); err != nil {
			h.failure(w, err)
			return
		}
		h.Logger.Info("invitation.sent", "invitation_id", inv.ID)
		reply(w, 200, map[string]bool{"ok": true})
		return
	}
	org, err := h.Store.AdmissionOrganization(ctx, identity.UserID, identity.OrganizationID)
	if err != nil {
		h.failure(w, err)
		return
	}
	if r.Method == http.MethodGet {
		reply(w, 200, map[string]any{"organization_id": org, "registration_mode": h.Config.Mode})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &body) {
		return
	}
	email, err := h.Email(ctx, identity.UserID)
	if err != nil {
		if errors.Is(err, sessionauth.ErrEmailUnverified) {
			fail(w, 403, "verified_email_required", "Use a verified primary email to continue.")
		} else {
			h.failure(w, err)
		}
		return
	}
	var hash []byte
	if body.Token != "" {
		if len(body.Token) != 43 {
			h.failure(w, storage.ErrInvitationInvalid)
			return
		}
		hash = tokenHash(body.Token)
	}
	if identity.OrganizationID == "" {
		if h.Config.Mode == "disabled" {
			h.failure(w, storage.ErrAccessRequired)
			return
		}
		if len(hash) > 0 {
			inv, err := h.Store.LookupInvitation(ctx, hash)
			if err != nil {
				h.failure(w, err)
				return
			}
			if inv.Email != email {
				h.failure(w, storage.ErrInvitationInvalid)
				return
			}
		} else if h.Config.Mode != "open" {
			h.failure(w, storage.ErrAccessRequired)
			return
		}
		fail(w, 409, "organization_required", "Create your workspace to continue.")
		return
	}
	grants := storage.AdmissionGrants{Plan: h.Config.DefaultPlan, Addons: h.Config.Addons}
	// Clerk verified this address, so it is trusted as a recipient without a
	// challenge. An address the dispatch guard could never match is skipped
	// rather than blocking admission.
	if canonical, err := recipients.CanonicalDestination("email", email); err == nil {
		grants.RecipientEmail = canonical
	}
	// A name lookup failure must not block admission; the email stands in.
	var name string
	if h.Name != nil {
		if name, err = h.Name(ctx, identity.UserID); err != nil {
			h.Logger.Warn("admission.name_lookup_failed", "error", err)
			name = ""
		}
	}
	principal, err := h.Store.Admit(ctx, identity, name, email, hash, h.Config.Mode, service.CurrentAPIVersion, grants)
	if err != nil {
		h.failure(w, err)
		return
	}
	// A catalog failure must not undo a committed admission. The mailbox
	// connect path syncs again, so the user can still finish onboarding.
	if len(h.Config.Addons) > 0 && h.SyncCatalog != nil {
		if err := h.SyncCatalog(ctx, principal.OrgID); err != nil {
			h.Logger.Warn("admission.catalog_sync_failed", "workspace_id", principal.OrgID, "err", err)
		}
	}
	if h.OnAdmitted != nil {
		h.OnAdmitted(ctx, principal.OrgID)
	}
	h.Logger.Info("admission.completed", "workspace_id", principal.OrgID, "clerk_user_id", identity.UserID)
	reply(w, 200, map[string]string{"organization_id": identity.OrganizationID})
}
func (h *Handler) failure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, storage.ErrRateLimited):
		w.Header().Set("Retry-After", "3600")
		fail(w, 429, "rate_limited", "Too many requests. Please try again in an hour.")
	case errors.Is(err, storage.ErrInvitationInvalid):
		fail(w, 403, "invitation_invalid", "This invitation is expired, already used, or belongs to a different email.")
	case errors.Is(err, storage.ErrAccessRequired):
		fail(w, 403, "access_required", "Your account does not have access yet. Request access or use the link in your invitation email.")
	default:
		h.Logger.Error("admission.failed")
		fail(w, 503, "unavailable", "Something went wrong. Please try again.")
	}
}
