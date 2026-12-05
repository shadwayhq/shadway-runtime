// Package connections owns the Connection resource: a workspace's authorized
// link to a business app. It lists the connector catalog with each app's
// availability, runs the connect flow (our own OAuth client with PKCE and
// signed state, the auth broker when we have no client for a vendor, or a
// guided token form), stores credentials sealed per (org, mode, row), tests
// connections in plain language, and opens a connection for the executing
// path.
//
// Credentials follow the model-connection pattern: write-only, sealed with
// the tenant, mode and row as authenticated context, health-marked on use and
// on refusal. Open is the only function that decrypts them, and it returns a
// connectors.Connection whose HTTP client attaches them; no token leaves this
// package in a value that can be logged or rendered.
package connections

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/broker"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/oauth"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Errors callers branch on.
var (
	ErrPermission    = errors.New("connections: a signed-in person is required")
	ErrNotFound      = errors.New("connections: no such connection or app")
	ErrComingSoon    = errors.New("connections: the app is coming soon")
	ErrNotConfigured = errors.New("connections: the app is not configured on this deployment")
	ErrInput         = errors.New("connections: invalid input")
	ErrInactive      = errors.New("connections: the connection is not active")
	// ErrNeedsReconnect is an inactive connection whose sign-in stopped
	// working; reconnecting it makes it active again.
	ErrNeedsReconnect = fmt.Errorf("%w: it needs reconnecting", ErrInactive)
)

// Availability states.
const (
	StateAvailable     = "available"
	StateNotConfigured = "not_configured"
	StateComingSoon    = "coming_soon"
)

// Connect paths.
const (
	ViaDirect = "direct"
	ViaBroker = "broker"
	ViaForm   = "form"
)

const (
	stateTTL         = 15 * time.Minute
	refreshSkew      = 2 * time.Minute
	healthTimeout    = 2 * time.Second
	maxIntendedUse   = 2000
	maxDisplayName   = 120
	vendorHTTPBudget = 60 * time.Second
)

// Provider is the deployment's OAuth client for one vendor family.
type Provider struct {
	ClientID     string
	ClientSecret string
	// Tenant fills {tenant} in the vendor's URLs (Microsoft); empty means
	// "common".
	Tenant string
}

// Configured reports whether both halves of the client are set.
func (p Provider) Configured() bool { return p.ClientID != "" && p.ClientSecret != "" }

// Config assembles the service.
type Config struct {
	Registry *connectors.StaticRegistry
	Store    Store
	// MasterKey seals credentials and signs OAuth state.
	MasterKey []byte
	// RedirectURL is the OAuth callback, GET /v1/connections/oauth/callback.
	RedirectURL string
	// AppBaseURL is the dashboard origin; people land on /connected.
	AppBaseURL string
	// HookBaseURL is where vendors deliver webhooks: deliveries arrive at
	// <HookBaseURL>/ingress/connectors/{hook}. Empty turns push
	// subscriptions off; triggers then run on their poll alone.
	HookBaseURL string
	// Providers maps an OAuth provider ("google", "microsoft") to our client.
	Providers map[string]Provider
	// Broker and BrokerAuthConfigs enable the fallback auth broker: the map
	// is broker toolkit → auth config id.
	Broker            *broker.Client
	BrokerAuthConfigs map[string]string
	// Transport is the base transport for vendor and token calls.
	Transport http.RoundTripper
	Now       func() time.Time
	Logger    *slog.Logger
}

// Store is the persistence the service needs.
type Store interface {
	InsertConnection(ctx context.Context, c storage.NewConnection) (storage.Connection, error)
	Connection(ctx context.Context, orgID, mode, id string) (storage.Connection, error)
	ListConnections(ctx context.Context, orgID, mode, connectorID string, afterCreated *time.Time, afterID string, limit int32) ([]storage.Connection, error)
	ConnectionSecret(ctx context.Context, orgID, mode, id string) (storage.ConnectionSecret, error)
	ActivateConnection(ctx context.Context, a storage.ActivateConnection) error
	RotateConnectionCredentials(ctx context.Context, orgID, mode, id string, version int64, encrypted []byte, expiresAt *time.Time) error
	MarkConnectionUsed(ctx context.Context, id string, at time.Time) error
	MarkConnectionFailed(ctx context.Context, id string, at time.Time, message string) error
	MarkConnectionTested(ctx context.Context, orgID, mode, id string, at time.Time, message string) error
	RevokeConnection(ctx context.Context, orgID, mode, id string) error
	InsertConnectionOAuthState(ctx context.Context, st storage.ConnectionOAuthState) error
	ConsumeConnectionOAuthState(ctx context.Context, nonceHash []byte) (storage.ConnectionOAuthState, error)
	UpsertConnectorRequest(ctx context.Context, orgID, connectorID, requestedBy, intendedUse string) (storage.ConnectorRequest, error)
	ConnectorRequestCounts(ctx context.Context, orgID string) (map[string]int64, error)
	ClaimConnectorEffect(ctx context.Context, connectionID, key string, fingerprint []byte) (storage.ConnectorEffect, bool, error)
	CompleteConnectorEffect(ctx context.Context, connectionID, key string, e storage.ConnectorEffect) error
}

// Service is the connections use-cases.
type Service struct {
	cfg    Config
	cipher *secrets.Cipher
	now    func() time.Time
	log    *slog.Logger

	usedMu   sync.Mutex
	lastUsed map[string]time.Time
}

// Actor is who is acting. Connecting and deleting need a person: OAuth needs
// a browser, and a connection grants the workspace access to their account.
type Actor struct {
	OrgID  string
	Mode   string
	UserID string
	// APIKeyID identifies an API key caller; it may read and may request an
	// app, but not connect or disconnect one.
	APIKeyID string
}

// New builds the service.
func New(cfg Config) (*Service, error) {
	if cfg.Registry == nil || cfg.Store == nil {
		return nil, errors.New("connections: registry and store are required")
	}
	cipher, err := secrets.NewCipher(cfg.MasterKey)
	if err != nil {
		return nil, err
	}
	s := &Service{cfg: cfg, cipher: cipher, now: cfg.Now, log: cfg.Logger, lastUsed: make(map[string]time.Time)}
	if s.now == nil {
		s.now = time.Now
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.cfg.Transport == nil {
		s.cfg.Transport = http.DefaultTransport
	}
	return s, nil
}

// Registry returns the connector registry.
func (s *Service) Registry() *connectors.StaticRegistry { return s.cfg.Registry }

// Effects returns the store-claimed idempotency floor for connector writes.
func (s *Service) Effects() connectors.Effects { return effects{store: s.cfg.Store} }

// Availability is whether and how an app can be connected here.
type Availability struct {
	State  string
	Reason string
	Via    string
}

// Availability reports whether an app can be connected on this deployment.
// A missing OAuth client falls back to the auth broker when the broker has an
// auth config for the app; otherwise the app is not_configured, with a reason
// an operator can act on. Nothing falls back silently to anything else.
func (s *Service) Availability(m connectors.Manifest) Availability {
	if m.Status == connectors.StatusComingSoon {
		return Availability{State: StateComingSoon, Reason: m.Name + " isn't available yet."}
	}
	switch m.Auth.Kind {
	case connectors.AuthAPIToken, connectors.AuthBasic:
		return Availability{State: StateAvailable, Via: ViaForm}
	case connectors.AuthOAuth2:
		o := m.Auth.OAuth2
		if s.cfg.Providers[o.Provider].Configured() && s.cfg.RedirectURL != "" {
			return Availability{State: StateAvailable, Via: ViaDirect}
		}
	}
	if s.brokerFor(m) != "" {
		return Availability{State: StateAvailable, Via: ViaBroker}
	}
	return Availability{State: StateNotConfigured, Reason: notConfiguredReason(m, s.cfg.RedirectURL == "")}
}

func notConfiguredReason(m connectors.Manifest, noRedirect bool) string {
	if m.Auth.OAuth2 == nil {
		return m.Name + " can't be connected on this deployment yet."
	}
	family := strings.ToUpper(m.Auth.OAuth2.Provider)
	if noRedirect {
		return fmt.Sprintf("%s sign-in isn't set up on this deployment: set SHADWAYD_PUBLIC_BASE_URL or SHADWAYD_CONNECTOR_OAUTH_REDIRECT_URL, and SHADWAYD_%s_OAUTH_CLIENT_ID and SHADWAYD_%s_OAUTH_CLIENT_SECRET.", m.Name, family, family)
	}
	return fmt.Sprintf("%s sign-in isn't set up on this deployment: set SHADWAYD_%s_OAUTH_CLIENT_ID and SHADWAYD_%s_OAUTH_CLIENT_SECRET, or configure the auth broker for it.", m.Name, family, family)
}

func (s *Service) brokerFor(m connectors.Manifest) string {
	if s.cfg.Broker == nil || m.Auth.Broker == nil {
		return ""
	}
	return s.cfg.BrokerAuthConfigs[m.Auth.Broker.Toolkit]
}

// CatalogEntry is one app in the catalog with its availability here.
type CatalogEntry struct {
	Manifest     connectors.Manifest
	Availability Availability
	// Requested counts people in the workspace who asked for a coming-soon app.
	Requested int64
}

// Catalog lists every app, coming-soon ones included.
func (s *Service) Catalog(ctx context.Context, orgID string) ([]CatalogEntry, error) {
	counts, err := s.cfg.Store.ConnectorRequestCounts(ctx, orgID)
	if err != nil {
		return nil, err
	}
	manifests := s.cfg.Registry.List()
	out := make([]CatalogEntry, 0, len(manifests))
	for _, m := range manifests {
		out = append(out, CatalogEntry{Manifest: m, Availability: s.Availability(m), Requested: counts[m.ID]})
	}
	return out, nil
}

// CatalogEntry returns one app.
func (s *Service) CatalogEntry(ctx context.Context, orgID, id string) (CatalogEntry, error) {
	m, ok := s.cfg.Registry.Manifest(id)
	if !ok {
		return CatalogEntry{}, ErrNotFound
	}
	counts, err := s.cfg.Store.ConnectorRequestCounts(ctx, orgID)
	if err != nil {
		return CatalogEntry{}, err
	}
	return CatalogEntry{Manifest: m, Availability: s.Availability(m), Requested: counts[m.ID]}, nil
}

// RequestApp records that a person wants a coming-soon app and what for.
func (s *Service) RequestApp(ctx context.Context, actor Actor, connectorID, intendedUse string) (storage.ConnectorRequest, error) {
	requester := actor.UserID
	if requester == "" && actor.APIKeyID != "" {
		requester = "key:" + actor.APIKeyID
	}
	if requester == "" {
		return storage.ConnectorRequest{}, ErrPermission
	}
	m, ok := s.cfg.Registry.Manifest(connectorID)
	if !ok {
		return storage.ConnectorRequest{}, ErrNotFound
	}
	if m.Status != connectors.StatusComingSoon {
		return storage.ConnectorRequest{}, fmt.Errorf("%w: %s is already available", ErrInput, m.Name)
	}
	intendedUse = strings.TrimSpace(intendedUse)
	if len(intendedUse) > maxIntendedUse {
		return storage.ConnectorRequest{}, fmt.Errorf("%w: intended use is too long", ErrInput)
	}
	return s.cfg.Store.UpsertConnectorRequest(ctx, actor.OrgID, connectorID, requester, intendedUse)
}

// BeginParams starts a connection.
type BeginParams struct {
	ConnectorID string
	DisplayName string
	// AdminConsent sends the person to their organization's admin consent
	// page first, for apps whose scopes need an administrator.
	AdminConsent bool
	// Fields are guided-form values for token or basic auth. Write-only.
	Fields map[string]string
}

// NextStep is what the person does next.
type NextStep struct {
	// Kind is "redirect" (open URL), "form" (collect Form and call again with
	// Fields) or "none" (the connection is active).
	Kind string
	URL  string
	Form []connectors.AuthField
}

// Begin starts connecting an app. For OAuth it creates a pending connection
// and returns the URL to send the person to; for token auth it returns the
// form to fill, or activates the connection when the fields are supplied.
func (s *Service) Begin(ctx context.Context, actor Actor, p BeginParams) (storage.Connection, NextStep, error) {
	if actor.UserID == "" || actor.OrgID == "" {
		return storage.Connection{}, NextStep{}, ErrPermission
	}
	m, ok := s.cfg.Registry.Manifest(p.ConnectorID)
	if !ok {
		return storage.Connection{}, NextStep{}, ErrNotFound
	}
	avail := s.Availability(m)
	switch avail.State {
	case StateComingSoon:
		return storage.Connection{}, NextStep{}, ErrComingSoon
	case StateNotConfigured:
		return storage.Connection{}, NextStep{}, fmt.Errorf("%w: %s", ErrNotConfigured, avail.Reason)
	}
	name := strings.TrimSpace(p.DisplayName)
	if len(name) > maxDisplayName {
		return storage.Connection{}, NextStep{}, fmt.Errorf("%w: display name is too long", ErrInput)
	}
	if name == "" {
		name = m.Name
	}
	switch avail.Via {
	case ViaForm:
		if len(p.Fields) == 0 {
			return storage.Connection{}, NextStep{Kind: "form", Form: m.Auth.Fields}, nil
		}
		return s.beginForm(ctx, actor, m, name, p.Fields)
	case ViaBroker:
		return s.beginBroker(ctx, actor, m, name)
	}
	return s.beginOAuth(ctx, actor, m, name, p.AdminConsent)
}

func (s *Service) insertPending(ctx context.Context, actor Actor, m connectors.Manifest, name, kind string, settings map[string]string) (storage.Connection, error) {
	return s.cfg.Store.InsertConnection(ctx, storage.NewConnection{
		OrgID: actor.OrgID, Mode: actor.Mode, ConnectorID: m.ID, AuthKind: kind,
		DisplayName: name, Settings: settings, CreatedBy: actor.UserID,
	})
}

func (s *Service) beginOAuth(ctx context.Context, actor Actor, m connectors.Manifest, name string, adminConsent bool) (storage.Connection, NextStep, error) {
	provider := s.cfg.Providers[m.Auth.OAuth2.Provider]
	settings := map[string]string{}
	if provider.Tenant != "" {
		settings["tenant"] = provider.Tenant
	}
	conn, err := s.insertPending(ctx, actor, m, name, string(connectors.AuthOAuth2), settings)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	step := "authorize"
	if adminConsent && m.Auth.OAuth2.AdminConsentURL != "" {
		step = "admin_consent"
	}
	target, err := s.authorizeURL(ctx, conn, m, step)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	return conn, NextStep{Kind: "redirect", URL: target}, nil
}

// statePayload is sealed into a pending authorization.
type statePayload struct {
	Verifier       string `json:"verifier,omitempty"`
	BrokerAccount  string `json:"broker_account,omitempty"`
	ConnectorID    string `json:"connector_id"`
	RequestedScope string `json:"requested_scope,omitempty"`
}

func (s *Service) authorizeURL(ctx context.Context, conn storage.Connection, m connectors.Manifest, step string) (string, error) {
	state, nonce, err := oauth.NewState(s.cfg.MasterKey)
	if err != nil {
		return "", err
	}
	payload := statePayload{ConnectorID: m.ID}
	cfg := s.oauthConfig(m, conn.Settings)
	var target string
	if step == "admin_consent" {
		target, err = adminConsentURL(m, cfg, conn.Settings, state)
	} else {
		var challenge string
		payload.Verifier, challenge, err = oauth.PKCE()
		if err == nil {
			target, err = cfg.AuthCodeURL(state, challenge)
		}
	}
	if err != nil {
		return "", err
	}
	if err := s.saveState(ctx, conn, step, nonce, payload); err != nil {
		return "", err
	}
	return target, nil
}

func adminConsentURL(m connectors.Manifest, cfg oauth.Config, settings map[string]string, state string) (string, error) {
	u, err := url.Parse(fillTenant(m.Auth.OAuth2.AdminConsentURL, settings))
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", cfg.RedirectURL)
	q.Set("state", state)
	q.Set("scope", strings.Join(cfg.Scopes, " "))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (s *Service) saveState(ctx context.Context, conn storage.Connection, step, nonce string, payload statePayload) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	hash := nonceHash(nonce)
	sealed, err := s.cipher.SealFor(statePurpose(hash), raw)
	if err != nil {
		return err
	}
	return s.cfg.Store.InsertConnectionOAuthState(ctx, storage.ConnectionOAuthState{
		NonceHash: hash, ConnectionID: conn.ID, OrgID: conn.OrgID, Mode: conn.Mode, Step: step,
		EncryptedVerifier: sealed, ExpiresAt: s.now().Add(stateTTL),
	})
}

func (s *Service) beginBroker(ctx context.Context, actor Actor, m connectors.Manifest, name string) (storage.Connection, NextStep, error) {
	if s.cfg.RedirectURL == "" {
		return storage.Connection{}, NextStep{}, fmt.Errorf("%w: the connection callback address is not configured", ErrNotConfigured)
	}
	conn, err := s.insertPending(ctx, actor, m, name, string(connectors.AuthBroker), nil)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	state, nonce, err := oauth.NewState(s.cfg.MasterKey)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	callback := s.cfg.RedirectURL + "?" + url.Values{"state": {state}}.Encode()
	link, err := s.cfg.Broker.Link(ctx, brokerUser(actor.OrgID, actor.Mode), s.brokerFor(m), callback)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	if err := s.saveState(ctx, conn, "broker", nonce, statePayload{ConnectorID: m.ID, BrokerAccount: link.ConnectedAccountID}); err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	return conn, NextStep{Kind: "redirect", URL: link.RedirectURL}, nil
}

func (s *Service) beginForm(ctx context.Context, actor Actor, m connectors.Manifest, name string, fields map[string]string) (storage.Connection, NextStep, error) {
	clean := make(map[string]string, len(m.Auth.Fields))
	for _, f := range m.Auth.Fields {
		v := strings.TrimSpace(fields[f.Key])
		if f.Required && v == "" {
			return storage.Connection{}, NextStep{}, fmt.Errorf("%w: %s is required", ErrInput, f.Label)
		}
		if len(v) > 8192 {
			return storage.Connection{}, NextStep{}, fmt.Errorf("%w: %s is too long", ErrInput, f.Label)
		}
		if v != "" {
			clean[f.Key] = v
		}
	}
	conn, err := s.insertPending(ctx, actor, m, name, string(m.Auth.Kind), nil)
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	sealed, err := s.seal(conn.OrgID, conn.Mode, conn.ID, credentials{Fields: clean})
	if err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	if err := s.cfg.Store.ActivateConnection(ctx, storage.ActivateConnection{OrgID: conn.OrgID, Mode: conn.Mode, ID: conn.ID, EncryptedCredentials: sealed}); err != nil {
		return storage.Connection{}, NextStep{}, err
	}
	conn, err = s.cfg.Store.Connection(ctx, conn.OrgID, conn.Mode, conn.ID)
	return conn, NextStep{Kind: "none"}, err
}

// CallbackResult is where the person's browser goes after the callback.
type CallbackResult struct {
	ConnectionID string
	// Status is "connected", "continue" (another sign-in step) or "failed".
	Status string
	Reason string
	// Next is the URL to redirect to.
	Next string
}

// Callback completes an authorization from the vendor's (or the broker's)
// redirect. It is reached without an API key; the signed, single-use state is
// the authentication, and it binds the result to the connection that began it.
func (s *Service) Callback(ctx context.Context, query url.Values) CallbackResult {
	nonce, err := oauth.SignedNonce(s.cfg.MasterKey, query.Get("state"))
	if err != nil {
		return s.finish(CallbackResult{Status: "failed", Reason: "invalid_state"})
	}
	hash := nonceHash(nonce)
	st, err := s.cfg.Store.ConsumeConnectionOAuthState(ctx, hash)
	if err != nil {
		return s.finish(CallbackResult{Status: "failed", Reason: "expired"})
	}
	result := CallbackResult{ConnectionID: st.ConnectionID}
	raw, err := s.cipher.OpenFor(statePurpose(hash), st.EncryptedVerifier)
	if err != nil {
		result.Status, result.Reason = "failed", "invalid_state"
		return s.finish(result)
	}
	var payload statePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		result.Status, result.Reason = "failed", "invalid_state"
		return s.finish(result)
	}
	m, ok := s.cfg.Registry.Manifest(payload.ConnectorID)
	if !ok {
		result.Status, result.Reason = "failed", "unknown_app"
		return s.finish(result)
	}
	if query.Get("error") != "" {
		result.Status, result.Reason = "failed", "denied"
		if query.Get("error") != "access_denied" {
			result.Reason = "vendor_error"
		}
		return s.finish(result)
	}
	conn, err := s.cfg.Store.Connection(ctx, st.OrgID, st.Mode, st.ConnectionID)
	if err != nil {
		result.Status, result.Reason = "failed", "connection_gone"
		return s.finish(result)
	}
	switch st.Step {
	case "admin_consent":
		if !strings.EqualFold(query.Get("admin_consent"), "true") {
			result.Status, result.Reason = "failed", "denied"
			return s.finish(result)
		}
		next, err := s.authorizeURL(ctx, conn, m, "authorize")
		if err != nil {
			result.Status, result.Reason = "failed", "internal"
			return s.finish(result)
		}
		result.Status, result.Next = "continue", next
		return result
	case "broker":
		err = s.completeBroker(ctx, conn, payload, query)
	default:
		err = s.completeOAuth(ctx, conn, m, payload, query.Get("code"))
	}
	if err != nil {
		s.log.Warn("connections: complete authorization", "connection", conn.ID, "connector", m.ID, "error", err)
		result.Status, result.Reason = "failed", "exchange_failed"
		return s.finish(result)
	}
	result.Status = "connected"
	return s.finish(result)
}

func (s *Service) finish(r CallbackResult) CallbackResult {
	if s.cfg.AppBaseURL == "" {
		return r
	}
	q := url.Values{"status": {r.Status}}
	if r.ConnectionID != "" {
		q.Set("connection", r.ConnectionID)
	}
	if r.Reason != "" {
		q.Set("reason", r.Reason)
	}
	r.Next = strings.TrimRight(s.cfg.AppBaseURL, "/") + "/connected?" + q.Encode()
	return r
}

func (s *Service) completeOAuth(ctx context.Context, conn storage.Connection, m connectors.Manifest, payload statePayload, code string) error {
	if code == "" || len(code) > 4096 {
		return errors.New("missing authorization code")
	}
	cfg := s.oauthConfig(m, conn.Settings)
	tok, err := cfg.Exchange(ctx, s.tokenClient(), code, payload.Verifier, s.now())
	if err != nil {
		return err
	}
	settings := map[string]string{}
	label := ""
	if claims := oauth.IDClaims(tok.IDToken); claims != nil {
		for _, k := range []string{"email", "preferred_username", "upn"} {
			if v, ok := claims[k].(string); ok && v != "" {
				label = v
				break
			}
		}
		if tid, ok := claims["tid"].(string); ok && tid != "" {
			settings["tenant_id"] = tid
		}
	}
	if label != "" {
		settings["account"] = label
	}
	sealed, err := s.seal(conn.OrgID, conn.Mode, conn.ID, credentials{
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.TokenType, Expiry: tok.Expiry,
	})
	if err != nil {
		return err
	}
	scopes := tok.Scopes
	if len(scopes) == 0 {
		scopes = cfg.Scopes
	}
	var expires *time.Time
	if !tok.Expiry.IsZero() {
		expires = &tok.Expiry
	}
	return s.cfg.Store.ActivateConnection(ctx, storage.ActivateConnection{
		OrgID: conn.OrgID, Mode: conn.Mode, ID: conn.ID, EncryptedCredentials: sealed, ExpiresAt: expires,
		GrantedScopes: scopes, AccountLabel: label, Settings: settings,
	})
}

func (s *Service) completeBroker(ctx context.Context, conn storage.Connection, payload statePayload, query url.Values) error {
	if status := query.Get("status"); status != "" && !strings.EqualFold(status, "success") {
		return fmt.Errorf("broker reported status %q", status)
	}
	account := payload.BrokerAccount
	if returned := query.Get("connected_account_id"); returned != "" && returned != account {
		return errors.New("broker returned a different account than it linked")
	}
	acct, err := s.cfg.Broker.Account(ctx, account)
	if err != nil {
		return err
	}
	if !acct.Active() && !strings.EqualFold(acct.Status, "initiated") {
		return fmt.Errorf("broker account status %q", acct.Status)
	}
	return s.cfg.Store.ActivateConnection(ctx, storage.ActivateConnection{
		OrgID: conn.OrgID, Mode: conn.Mode, ID: conn.ID, BrokerAccountID: account,
	})
}

// Get returns one connection.
func (s *Service) Get(ctx context.Context, actor Actor, id string) (storage.Connection, error) {
	conn, err := s.cfg.Store.Connection(ctx, actor.OrgID, actor.Mode, id)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Connection{}, ErrNotFound
	}
	return conn, err
}

// List pages a workspace's connections.
func (s *Service) List(ctx context.Context, actor Actor, connectorID string, afterCreated *time.Time, afterID string, limit int) ([]storage.Connection, error) {
	return s.cfg.Store.ListConnections(ctx, actor.OrgID, actor.Mode, connectorID, afterCreated, afterID, int32(limit))
}

// Paused maps each app to the operations paused until it is connected or
// reconnected.
func (s *Service) Paused(ctx context.Context, actor Actor) (map[string][]string, error) {
	w, ok := s.cfg.Store.(interface {
		AppWaits(ctx context.Context, orgID, mode string) ([]storage.AppWait, error)
	})
	if !ok {
		return nil, nil
	}
	waits, err := w.AppWaits(ctx, actor.OrgID, actor.Mode)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string)
	for _, wt := range waits {
		out[wt.ConnectorID] = append(out[wt.ConnectorID], wt.OperationID)
	}
	return out, nil
}

// Delete revokes a connection: the broker's credential is deleted, ours is
// erased, and the row stays as a tombstone for history.
func (s *Service) Delete(ctx context.Context, actor Actor, id string) error {
	if actor.UserID == "" {
		return ErrPermission
	}
	secret, err := s.cfg.Store.ConnectionSecret(ctx, actor.OrgID, actor.Mode, id)
	if errors.Is(err, storage.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if secret.Status == "revoked" {
		return ErrNotFound
	}
	if secret.BrokerAccountID != "" && s.cfg.Broker != nil {
		if err := s.cfg.Broker.Delete(ctx, secret.BrokerAccountID); err != nil {
			s.log.Warn("connections: delete brokered account", "connection", id, "error", err)
		}
	}
	err = s.cfg.Store.RevokeConnection(ctx, actor.OrgID, actor.Mode, id)
	if errors.Is(err, storage.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// Test checks a connection: the permissions granted against those the app
// needs, then a live read when the connector can make one. Missing
// permissions are reported in plain language.
func (s *Service) Test(ctx context.Context, actor Actor, id string) (connectors.TestResult, error) {
	rec, err := s.Get(ctx, actor, id)
	if err != nil {
		return connectors.TestResult{}, err
	}
	m, ok := s.cfg.Registry.Manifest(rec.ConnectorID)
	if !ok {
		return connectors.TestResult{}, ErrNotFound
	}
	if rec.Status == "pending" {
		return connectors.TestResult{Message: "This connection hasn't finished signing in yet."}, nil
	}
	if rec.Status == "revoked" {
		return connectors.TestResult{}, ErrNotFound
	}
	result := connectors.TestResult{OK: true, Account: rec.AccountLabel, Message: "The connection works."}
	if m.Auth.OAuth2 != nil && !rec.Brokered {
		result.Missing = missingScopes(m.Auth.OAuth2.Scopes, rec.GrantedScopes)
	}
	if adapter, ok := s.cfg.Registry.Get(rec.ConnectorID); ok {
		if tester, ok := adapter.(connectors.Tester); ok {
			conn, err := s.Open(ctx, actor.OrgID, actor.Mode, id)
			if err != nil {
				result = connectors.TestResult{Account: rec.AccountLabel, Message: connectors.MessageOf(err)}
			} else if live, err := tester.Test(ctx, conn); err != nil {
				result = connectors.TestResult{Account: rec.AccountLabel, Message: connectors.MessageOf(err)}
			} else {
				if live.Account == "" {
					live.Account = result.Account
				}
				live.Missing = append(result.Missing, live.Missing...)
				result = live
			}
		}
	}
	if len(result.Missing) > 0 {
		result.OK = false
		purposes := make([]string, 0, len(result.Missing))
		for _, p := range result.Missing {
			purposes = append(purposes, p.Purpose)
		}
		result.Message = "The connection is missing permissions. Reconnect and approve: " + strings.Join(purposes, " ")
	}
	message := ""
	if !result.OK {
		message = result.Message
	}
	if err := s.cfg.Store.MarkConnectionTested(ctx, actor.OrgID, actor.Mode, id, s.now(), message); err != nil {
		s.log.Warn("connections: record test", "connection", id, "error", err)
	}
	return result, nil
}

// missingScopes compares requested with granted scopes. Identity scopes are
// not always echoed and are ignored; Graph scopes are compared by their short
// name because the token endpoint may return either form.
func missingScopes(requested []connectors.OAuthScope, granted []string) []connectors.MissingPermission {
	if len(granted) == 0 {
		return nil
	}
	have := make(map[string]bool, len(granted))
	for _, g := range granted {
		have[shortScope(g)] = true
	}
	var missing []connectors.MissingPermission
	for _, r := range requested {
		switch strings.ToLower(r.Name) {
		case "openid", "profile", "email", "offline_access":
			continue
		}
		if !have[shortScope(r.Name)] {
			missing = append(missing, connectors.MissingPermission{Scope: r.Name, Purpose: r.Purpose})
		}
	}
	return missing
}

func shortScope(scope string) string {
	scope = strings.ToLower(strings.TrimSpace(scope))
	if strings.HasPrefix(scope, "https://graph.microsoft.com/") {
		return strings.TrimPrefix(scope, "https://graph.microsoft.com/")
	}
	return scope
}

// Metadata reads pickers and fields for a connection, for the builder.
func (s *Service) Metadata(ctx context.Context, actor Actor, id string, scope connectors.Scope) (connectors.Catalog, error) {
	rec, err := s.Get(ctx, actor, id)
	if err != nil {
		return connectors.Catalog{}, err
	}
	adapter, ok := s.cfg.Registry.Get(rec.ConnectorID)
	if !ok {
		return connectors.Catalog{}, ErrNotFound
	}
	conn, err := s.Open(ctx, actor.OrgID, actor.Mode, id)
	if err != nil {
		return connectors.Catalog{}, err
	}
	return adapter.Metadata(ctx, conn, scope)
}

func nonceHash(nonce string) []byte {
	sum := sha256.Sum256([]byte(nonce))
	return sum[:]
}

func statePurpose(hash []byte) string {
	return fmt.Sprintf("connection-oauth-state:%x", hash)
}

func brokerUser(orgID, mode string) string { return orgID + ":" + mode }

func fillTenant(raw string, settings map[string]string) string {
	tenant := settings["tenant"]
	if tenant == "" {
		tenant = "common"
	}
	return strings.ReplaceAll(raw, "{tenant}", url.PathEscape(tenant))
}

func (s *Service) oauthConfig(m connectors.Manifest, settings map[string]string) oauth.Config {
	o := m.Auth.OAuth2
	provider := s.cfg.Providers[o.Provider]
	return oauth.Config{
		ClientID: provider.ClientID, ClientSecret: provider.ClientSecret,
		AuthorizeURL: fillTenant(o.AuthorizeURL, settings), TokenURL: fillTenant(o.TokenURL, settings),
		RedirectURL: s.cfg.RedirectURL, Scopes: o.ScopeNames(), AuthParams: o.AuthParams,
	}
}

func (s *Service) tokenClient() *http.Client {
	return &http.Client{Transport: s.cfg.Transport, Timeout: 30 * time.Second}
}
