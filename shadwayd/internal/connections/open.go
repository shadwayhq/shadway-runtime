package connections

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/broker"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/oauth"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// credentials is the sealed payload of a connection.
type credentials struct {
	AccessToken  string            `json:"access_token,omitempty"`
	RefreshToken string            `json:"refresh_token,omitempty"`
	TokenType    string            `json:"token_type,omitempty"`
	Expiry       time.Time         `json:"expiry,omitzero"`
	Fields       map[string]string `json:"fields,omitempty"`
}

// credentialPurpose binds sealed credentials to one tenant, mode and row, so
// a ciphertext copied anywhere else fails to open.
func credentialPurpose(orgID, mode, id string) string {
	raw, _ := json.Marshal([]string{"connection", orgID, mode, id})
	return string(raw)
}

func (s *Service) seal(orgID, mode, id string, c credentials) ([]byte, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return s.cipher.SealFor(credentialPurpose(orgID, mode, id), raw)
}

func (s *Service) open(secret storage.ConnectionSecret) (credentials, error) {
	raw, err := s.cipher.OpenFor(credentialPurpose(secret.OrgID, secret.Mode, secret.ID), secret.EncryptedCredentials)
	if err != nil {
		return credentials{}, err
	}
	defer clear(raw)
	var c credentials
	if err := json.Unmarshal(raw, &c); err != nil {
		return credentials{}, err
	}
	return c, nil
}

// CredentialRef is the handle a recipe node carries instead of credentials:
// ccn:1:<org>:<mode>:<connection>. It is a lookup key, never authority; the
// executing path re-derives the scope and checks it with OpenRef.
func CredentialRef(orgID, mode, connectionID string) string {
	return strings.Join([]string{"ccn", "1", orgID, mode, connectionID}, ":")
}

// OpenRef opens a connection by its credential ref after checking that the
// ref belongs to the scope the caller derived server-side.
func (s *Service) OpenRef(ctx context.Context, ref, orgID, mode string) (connectors.Connection, error) {
	parts := strings.Split(ref, ":")
	if len(parts) != 5 || parts[0] != "ccn" || parts[1] != "1" {
		return connectors.Connection{}, fmt.Errorf("connections: malformed credential ref")
	}
	if parts[2] != orgID || parts[3] != mode {
		return connectors.Connection{}, fmt.Errorf("connections: credential ref belongs to another workspace")
	}
	return s.Open(ctx, orgID, mode, parts[4])
}

// Open resolves a connection for the executing path, after an Allow verdict,
// and for the builder's metadata reads. The returned connection's client
// attaches credentials (refreshing them as needed) or relays through the auth
// broker; the credentials themselves never leave this package.
func (s *Service) Open(ctx context.Context, orgID, mode, id string) (connectors.Connection, error) {
	secret, err := s.cfg.Store.ConnectionSecret(ctx, orgID, mode, id)
	if errors.Is(err, storage.ErrNotFound) {
		return connectors.Connection{}, connectors.Wrap(connectors.CodeNotFound, ErrNotFound, "The connection was not found.")
	}
	if err != nil {
		return connectors.Connection{}, connectors.Wrap(connectors.CodeUnavailable, err, "The connection could not be read.")
	}
	switch secret.Status {
	case "active":
	case "needs_attention":
		return connectors.Connection{}, connectors.Wrap(connectors.CodeRejected, ErrNeedsReconnect, "This connection needs to be reconnected.")
	default:
		return connectors.Connection{}, connectors.Wrap(connectors.CodeRejected, ErrInactive, "This connection is not active.")
	}
	m, ok := s.cfg.Registry.Manifest(secret.ConnectorID)
	if !ok {
		return connectors.Connection{}, connectors.Wrap(connectors.CodeUnavailable, ErrNotFound, "The app for this connection is no longer offered.")
	}
	var transport http.RoundTripper
	switch {
	case secret.BrokerAccountID != "":
		if s.cfg.Broker == nil {
			return connectors.Connection{}, connectors.Errorf(connectors.CodeUnavailable, "The sign-in broker for this connection is not configured.")
		}
		transport = &broker.Transport{Client: s.cfg.Broker, ConnectedAccountID: secret.BrokerAccountID}
	case secret.AuthKind == string(connectors.AuthOAuth2):
		creds, err := s.open(secret)
		if err != nil {
			return connectors.Connection{}, connectors.Wrap(connectors.CodeUnavailable, err, "The connection's credentials could not be opened.")
		}
		transport = &oauth.Transport{Base: s.cfg.Transport, Source: &tokenSource{
			svc: s, manifest: m, secret: secret, token: creds.AccessToken, refresh: creds.RefreshToken, expiry: creds.Expiry,
		}}
	case secret.AuthKind == string(connectors.AuthAPIToken) || secret.AuthKind == string(connectors.AuthBasic):
		creds, err := s.open(secret)
		if err != nil {
			return connectors.Connection{}, connectors.Wrap(connectors.CodeUnavailable, err, "The connection's credentials could not be opened.")
		}
		transport = &staticAuth{base: s.cfg.Transport, header: staticHeader(secret.AuthKind, creds.Fields)}
	default:
		return connectors.Connection{}, connectors.Errorf(connectors.CodeUnavailable, "The connection has no usable credentials.")
	}
	transport = &health{base: transport, svc: s, id: secret.ID, name: m.Name}
	return connectors.Connection{
		ID: secret.ID, OrgID: secret.OrgID, Mode: secret.Mode, ConnectorID: secret.ConnectorID,
		Settings: secret.Settings, HTTP: &http.Client{Transport: transport, Timeout: vendorHTTPBudget}, Now: s.now,
	}, nil
}

func staticHeader(kind string, fields map[string]string) string {
	if kind == string(connectors.AuthBasic) {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(fields["username"]+":"+fields["password"]))
	}
	return "Bearer " + fields["api_token"]
}

type staticAuth struct {
	base   http.RoundTripper
	header string
}

func (a *staticAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", a.header)
	return a.base.RoundTrip(out)
}

// tokenSource holds one opened connection's access token and refreshes it
// through the vendor's token endpoint, re-sealing the result. Concurrent
// refreshes across workers are settled by the credential version: the loser
// rereads the winner's token.
type tokenSource struct {
	svc      *Service
	manifest connectors.Manifest

	mu      sync.Mutex
	secret  storage.ConnectionSecret
	token   string
	refresh string
	expiry  time.Time
	stale   string
}

func (t *tokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.svc.now()
	fresh := t.token != "" && t.token != t.stale && (t.expiry.IsZero() || now.Add(refreshSkew).Before(t.expiry))
	if fresh {
		return t.token, nil
	}
	if err := t.renew(ctx, now); err != nil {
		return "", err
	}
	return t.token, nil
}

func (t *tokenSource) Invalidate(_ context.Context, refused string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if refused == t.token {
		t.stale = refused
	}
}

func (t *tokenSource) renew(ctx context.Context, now time.Time) error {
	// Another worker may already have refreshed; prefer its token.
	current, err := t.svc.cfg.Store.ConnectionSecret(ctx, t.secret.OrgID, t.secret.Mode, t.secret.ID)
	if err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The connection could not be read.")
	}
	if current.Status != "active" {
		return connectors.Wrap(connectors.CodeRejected, ErrInactive, "This connection needs to be reconnected.")
	}
	creds, err := t.svc.open(current)
	if err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The connection's credentials could not be opened.")
	}
	if current.Version != t.secret.Version && creds.AccessToken != t.stale && (creds.Expiry.IsZero() || now.Add(refreshSkew).Before(creds.Expiry)) {
		t.secret, t.token, t.refresh, t.expiry = current, creds.AccessToken, creds.RefreshToken, creds.Expiry
		return nil
	}
	cfg := t.svc.oauthConfig(t.manifest, current.Settings)
	tok, err := cfg.Refresh(ctx, t.svc.tokenClient(), creds.RefreshToken, now)
	if err != nil {
		if connectors.CodeOf(err) == connectors.CodeRejected {
			t.svc.markFailed(ctx, current.ID, t.manifest.Name+" no longer accepts this connection's sign-in. Reconnect it.")
		}
		return err
	}
	next := credentials{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.TokenType, Expiry: tok.Expiry}
	sealed, err := t.svc.seal(current.OrgID, current.Mode, current.ID, next)
	if err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The refreshed credentials could not be stored.")
	}
	var expires *time.Time
	if !tok.Expiry.IsZero() {
		expires = &tok.Expiry
	}
	err = t.svc.cfg.Store.RotateConnectionCredentials(ctx, current.OrgID, current.Mode, current.ID, current.Version, sealed, expires)
	switch {
	case errors.Is(err, storage.ErrStaleCredentials):
		// A concurrent refresh won. Some vendors rotate refresh tokens, so
		// use the stored winner rather than our own result.
		return t.renew(ctx, now)
	case err != nil:
		return connectors.Wrap(connectors.CodeUnavailable, err, "The refreshed credentials could not be stored.")
	}
	current.Version++
	t.secret, t.token, t.refresh, t.expiry, t.stale = current, tok.AccessToken, tok.RefreshToken, tok.Expiry, ""
	return nil
}

// health records use and refusal on a connection for the Connections page.
// It never changes a call's outcome.
type health struct {
	base http.RoundTripper
	svc  *Service
	id   string
	name string
}

func (h *health) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := h.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		h.svc.markFailed(req.Context(), h.id, h.name+" no longer accepts this connection's sign-in. Reconnect it.")
	case resp.StatusCode < 400:
		h.svc.markUsed(req.Context(), h.id)
	}
	return resp, err
}

func (s *Service) markUsed(ctx context.Context, id string) {
	now := s.now()
	s.usedMu.Lock()
	last, ok := s.lastUsed[id]
	fresh := ok && now.Sub(last) < time.Minute
	if !fresh {
		s.lastUsed[id] = now
	}
	s.usedMu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
	defer cancel()
	if err := s.cfg.Store.MarkConnectionUsed(ctx, id, now); err != nil {
		s.log.Warn("connections: record use", "connection", id, "error", err)
	}
}

func (s *Service) markFailed(ctx context.Context, id, message string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
	defer cancel()
	if err := s.cfg.Store.MarkConnectionFailed(ctx, id, s.now(), message); err != nil {
		s.log.Warn("connections: record failure", "connection", id, "error", err)
	}
}

// EffectStore is the persistence behind connector idempotency.
type EffectStore interface {
	ClaimConnectorEffect(ctx context.Context, connectionID, key string, fingerprint []byte) (storage.ConnectorEffect, bool, error)
	CompleteConnectorEffect(ctx context.Context, connectionID, key string, e storage.ConnectorEffect) error
}

// StoreEffects adapts a store to the connector idempotency port.
func StoreEffects(store EffectStore) connectors.Effects { return effects{store: store} }

// effects adapts the store to the connector idempotency port.
type effects struct{ store EffectStore }

func (e effects) Claim(ctx context.Context, key connectors.EffectKey, fingerprint []byte) (connectors.Effect, bool, error) {
	rec, fresh, err := e.store.ClaimConnectorEffect(ctx, key.ConnectionID, key.IdempotencyKey, fingerprint)
	if err != nil {
		return connectors.Effect{}, false, err
	}
	out := connectors.Effect{State: connectors.EffectState(rec.State), Fingerprint: rec.Fingerprint, Code: connectors.Code(rec.ErrorCode), Message: rec.ErrorMessage}
	if len(rec.Output) > 0 {
		if err := json.Unmarshal(rec.Output, &out.Output); err != nil {
			return connectors.Effect{}, false, err
		}
	}
	return out, fresh, nil
}

func (e effects) Complete(ctx context.Context, key connectors.EffectKey, outcome connectors.Effect) error {
	var raw []byte
	if outcome.Output != nil {
		var err error
		if raw, err = json.Marshal(outcome.Output); err != nil {
			return err
		}
	}
	return e.store.CompleteConnectorEffect(ctx, key.ConnectionID, key.IdempotencyKey, storage.ConnectorEffect{
		State: string(outcome.State), Output: raw, ErrorCode: string(outcome.Code), ErrorMessage: outcome.Message,
	})
}
