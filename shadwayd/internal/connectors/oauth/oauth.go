// Package oauth implements the OAuth 2.0 authorization-code flow connectors
// use: PKCE (RFC 7636), signed single-use state, the code exchange, refresh,
// and an http.RoundTripper that attaches a connection's access token and
// refreshes it once when the vendor refuses it.
package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// maxTokenResponseBytes bounds a token endpoint's response.
const maxTokenResponseBytes = 64 << 10

// Config is one OAuth client for one authorization server.
type Config struct {
	ClientID     string
	ClientSecret string
	AuthorizeURL string
	TokenURL     string
	RedirectURL  string
	Scopes       []string
	// AuthParams are extra authorize parameters (access_type=offline).
	AuthParams map[string]string
}

// Token is a token endpoint's answer. It renders redacted.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Expiry       time.Time `json:"expiry,omitzero"`
	// Scopes are the scopes the server says it granted; empty when it did
	// not say.
	Scopes []string `json:"scopes,omitempty"`
	// IDToken is kept only to read the account's identity claims.
	IDToken string `json:"-"`
}

// String redacts the token.
func (t Token) String() string { return "oauth.Token(redacted)" }

// GoString redacts the token.
func (t Token) GoString() string { return t.String() }

// LogValue redacts the token.
func (t Token) LogValue() slog.Value { return slog.StringValue(t.String()) }

// Format redacts the token under every verb.
func (t Token) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(t.String())) }

// Expired reports whether the token expires within skew of now.
func (t Token) Expired(now time.Time, skew time.Duration) bool {
	return !t.Expiry.IsZero() && now.Add(skew).After(t.Expiry)
}

// PKCE returns a fresh code verifier and its S256 challenge.
func PKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("oauth: read random: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	return verifier, Challenge(verifier), nil
}

// Challenge is the S256 challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// NewState returns a fresh state value signed with key: a random nonce and
// its MAC. SignedNonce recovers the nonce and rejects a forged value before
// any lookup.
func NewState(key []byte) (state, nonce string, err error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("oauth: read random: %w", err)
	}
	nonce = base64.RawURLEncoding.EncodeToString(buf)
	return nonce + "." + stateMAC(key, nonce), nonce, nil
}

// ErrBadState is returned for a state value this deployment did not sign.
var ErrBadState = errors.New("oauth: state is not valid")

// SignedNonce verifies state and returns its nonce.
func SignedNonce(key []byte, state string) (string, error) {
	nonce, mac, ok := strings.Cut(state, ".")
	if !ok || nonce == "" || len(state) > 256 {
		return "", ErrBadState
	}
	if !hmac.Equal([]byte(mac), []byte(stateMAC(key, nonce))) {
		return "", ErrBadState
	}
	return nonce, nil
}

func stateMAC(key []byte, nonce string) string {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte("connector-oauth-state\x00" + nonce))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// AuthCodeURL is where the person is sent to grant access.
func (c Config) AuthCodeURL(state, challenge string) (string, error) {
	u, err := url.Parse(c.AuthorizeURL)
	if err != nil {
		return "", fmt.Errorf("oauth: authorize url: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.ClientID)
	q.Set("redirect_uri", c.RedirectURL)
	q.Set("scope", strings.Join(c.Scopes, " "))
	q.Set("state", state)
	if challenge != "" {
		q.Set("code_challenge", challenge)
		q.Set("code_challenge_method", "S256")
	}
	for k, v := range c.AuthParams {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Exchange trades an authorization code for a token.
func (c Config) Exchange(ctx context.Context, client *http.Client, code, verifier string, now time.Time) (Token, error) {
	form := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {c.RedirectURL},
	}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	return c.token(ctx, client, form, now)
}

// Refresh trades a refresh token for a new token. A server that rotates
// refresh tokens returns a new one; one that does not keeps the old one,
// which Refresh carries over.
func (c Config) Refresh(ctx context.Context, client *http.Client, refreshToken string, now time.Time) (Token, error) {
	if refreshToken == "" {
		return Token{}, connectors.Errorf(connectors.CodeRejected, "The connection has no refresh token. Reconnect it.")
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}
	if len(c.Scopes) > 0 {
		form.Set("scope", strings.Join(c.Scopes, " "))
	}
	tok, err := c.token(ctx, client, form, now)
	if err != nil {
		return Token{}, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = refreshToken
	}
	return tok, nil
}

type tokenWire struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    json.Number     `json:"expires_in"`
	Scope        string          `json:"scope"`
	IDToken      string          `json:"id_token"`
	Error        string          `json:"error"`
	Description  json.RawMessage `json:"error_description"`
}

func (c Config) token(ctx context.Context, client *http.Client, form url.Values, now time.Time) (Token, error) {
	form.Set("client_id", c.ClientID)
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, connectors.Wrap(connectors.CodeUnavailable, err, "The sign-in service address is not valid.")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Token{}, &connectors.Error{Code: connectors.CodeUnavailable, Message: "The sign-in service could not be reached.", Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponseBytes))
	if err != nil {
		return Token{}, &connectors.Error{Code: connectors.CodeUnavailable, Message: "The sign-in service's answer could not be read.", Retryable: true, Err: err}
	}
	var wire tokenWire
	decodeErr := json.Unmarshal(raw, &wire)
	if resp.StatusCode >= 400 || wire.Error != "" {
		// The body is never echoed: some servers repeat the submitted grant.
		cause := fmt.Errorf("token endpoint status %d error %q", resp.StatusCode, wire.Error)
		switch {
		case wire.Error == "invalid_grant" || wire.Error == "invalid_token" || wire.Error == "unauthorized_client":
			return Token{}, connectors.Wrap(connectors.CodeRejected, cause, "The sign-in was refused or has expired. Reconnect the app.")
		case wire.Error == "invalid_client":
			return Token{}, connectors.Wrap(connectors.CodeUnavailable, cause, "This deployment's app credentials for the vendor were refused.")
		case resp.StatusCode >= 500:
			return Token{}, &connectors.Error{Code: connectors.CodeUnavailable, Message: "The sign-in service is unavailable.", Retryable: true, Err: cause}
		}
		return Token{}, connectors.Wrap(connectors.CodeRejected, cause, "The sign-in service refused the request.")
	}
	if decodeErr != nil || wire.AccessToken == "" {
		return Token{}, connectors.Errorf(connectors.CodeUnavailable, "The sign-in service returned no access token.")
	}
	tok := Token{
		AccessToken: wire.AccessToken, RefreshToken: wire.RefreshToken, TokenType: wire.TokenType,
		IDToken: wire.IDToken, Scopes: strings.Fields(wire.Scope),
	}
	if secs, err := wire.ExpiresIn.Int64(); err == nil && secs > 0 {
		tok.Expiry = now.Add(time.Duration(secs) * time.Second)
	}
	return tok, nil
}

// IDClaims reads the unverified claims of an ID token received directly from
// the token endpoint over TLS (OpenID Connect Core 3.1.3.7 allows skipping
// signature validation in that case). It is used for display only: which
// account and tenant a connection belongs to.
func IDClaims(idToken string) map[string]any {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	return claims
}

// TokenSource yields a connection's current access token. Invalidate reports
// that the vendor refused a token, so the next call refreshes.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate(ctx context.Context, refused string)
}

// Transport attaches a bearer token to each request. When the vendor answers
// 401 it invalidates the token and retries once with a fresh one: the vendor
// refused the request before acting on it, so the retry cannot duplicate an
// effect.
type Transport struct {
	Source TokenSource
	Base   http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.Source.Token(req.Context())
	if err != nil {
		return nil, err
	}
	resp, err := t.base().RoundTrip(withBearer(req, token))
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	if err != nil || resp.StatusCode != http.StatusUnauthorized || !replayable {
		return resp, err
	}
	t.Source.Invalidate(req.Context(), token)
	fresh, err := t.Source.Token(req.Context())
	if err != nil || fresh == token {
		return resp, nil
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return resp, nil
		}
		retry.Body = body
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	return t.base().RoundTrip(withBearer(retry, fresh))
}

func (t *Transport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

func withBearer(req *http.Request, token string) *http.Request {
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+token)
	return out
}
