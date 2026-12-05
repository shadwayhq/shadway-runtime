// Package google is the shared Google Workspace layer for the Sheets, Drive,
// Gmail and Calendar connectors: the sign-in declaration, API hosts, the
// Google error mapping, and Drive push-notification channels.
//
// Sign-in and verification. Each connector requests only its own scopes with
// per-user consent (access_type=offline for a refresh token). Google
// classifies scopes: drive.file is non-sensitive (files the app created or
// the person opened with it); spreadsheets, calendar.events, gmail.send are
// sensitive and need OAuth app verification; gmail.modify and full drive are
// restricted and additionally need an annual third-party security assessment.
// Until verification clears, a deployment connects through the auth broker
// or runs with the app in testing mode (100 test users). Switching to our own
// verified client needs no connector change.
package google

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
)

// Identity and endpoints.
const (
	Family       = "google"
	Domain       = "google.com"
	authorizeURL = "https://accounts.google.com/o/oauth2/v2/auth"
	tokenURL     = "https://oauth2.googleapis.com/token"
)

// API hosts.
const (
	SheetsHost   = "https://sheets.googleapis.com"
	DriveHost    = "https://www.googleapis.com"
	GmailHost    = "https://gmail.googleapis.com"
	CalendarHost = "https://www.googleapis.com"
)

// Options configure a Google connector.
type Options struct {
	// APIBaseURL replaces every API host when set (a proxy or test double).
	APIBaseURL string
	Effects    connectors.Effects
	Gates      *rest.Gates
	Sleep      func(ctx context.Context, d time.Duration) error
}

// Host returns the base URL for an API host.
func (o Options) Host(host string) string {
	if o.APIBaseURL != "" {
		return strings.TrimRight(o.APIBaseURL, "/")
	}
	return host
}

// Auth declares the Google sign-in with the connector's own scopes.
func Auth(scopes []connectors.OAuthScope, brokerToolkit string) connectors.Auth {
	all := append([]connectors.OAuthScope{
		{Name: "openid", Purpose: "Sign you in."},
		{Name: "email", Purpose: "Show which account is connected."},
	}, scopes...)
	return connectors.Auth{
		Kind: connectors.AuthOAuth2,
		OAuth2: &connectors.OAuth2{
			Provider: "google", AuthorizeURL: authorizeURL, TokenURL: tokenURL, Scopes: all, PKCE: true,
			AuthParams: map[string]string{"access_type": "offline", "prompt": "consent", "include_granted_scopes": "true"},
			Verification: "Sensitive scopes need Google OAuth app verification; restricted scopes (gmail.modify, full drive) " +
				"also need a CASA security assessment. Prefer drive.file where it is enough.",
		},
		Broker: &connectors.Broker{Toolkit: brokerToolkit},
	}
}

// Limits are Google's practical per-user pacing. Sheets allows about 60
// requests per minute per user, which is the binding limit.
func Limits(rps float64) connectors.Limits {
	return connectors.Limits{RequestsPerSecond: rps, Burst: 10, Concurrency: 4, Pagination: "pageToken / nextPageToken", MaxUploadBytes: MaxUpload}
}

// MaxUpload is the largest file sent in one multipart upload (Google allows
// 5 MB for multipart; larger files need resumable uploads).
const MaxUpload = 5 << 20

// ErrorRules is the Google error map every Google manifest declares.
func ErrorRules() []connectors.ErrorRule {
	return []connectors.ErrorRule{
		{Match: "http:400", Code: connectors.CodeBadInput, Notes: "badRequest, invalid, INVALID_ARGUMENT, failedPrecondition"},
		{Match: "http:401", Code: connectors.CodeRejected, Notes: "authError: the connection is flagged for reconnection"},
		{Match: "http:403", Code: connectors.CodeRejected, Notes: "insufficientPermissions, forbidden, PERMISSION_DENIED"},
		{Match: "vendor:userRateLimitExceeded", Code: connectors.CodeUnavailable, Notes: "Google reports per-user rate limits as 403; retryable"},
		{Match: "http:404", Code: connectors.CodeNotFound, Notes: "notFound"},
		{Match: "http:409", Code: connectors.CodeRejected, Notes: "duplicate"},
		{Match: "http:410", Code: connectors.CodeNotFound, Notes: "an expired sync or page token; the poll re-baselines"},
		{Match: "http:429", Code: connectors.CodeUnavailable, Notes: "RESOURCE_EXHAUSTED; Retry-After is honored"},
		{Match: "http:5xx", Code: connectors.CodeUnknownOutcome, Notes: "any server error after a write was sent; unavailable on a read"},
	}
}

type googleError struct {
	Error struct {
		Code   int    `json:"code"`
		Status string `json:"status"`
		Errors []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

// MapError refines the status mapping with Google's error reasons.
func MapError(status int, _ http.Header, body []byte) *connectors.Error {
	var ge googleError
	if json.Unmarshal(body, &ge) != nil {
		return nil
	}
	reason := ge.Error.Status
	if len(ge.Error.Errors) > 0 && ge.Error.Errors[0].Reason != "" {
		reason = ge.Error.Errors[0].Reason
	}
	if reason == "" {
		return nil
	}
	cause := fmt.Errorf("google %d %s", status, reason)
	switch reason {
	case "rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded", "RESOURCE_EXHAUSTED", "sharingRateLimitExceeded":
		return &connectors.Error{Code: connectors.CodeUnavailable, Message: "Google is rate limiting requests. Try again shortly.", Retryable: true, Err: cause}
	case "notFound", "NOT_FOUND":
		return connectors.Wrap(connectors.CodeNotFound, cause, "The item was not found in Google Workspace.")
	case "insufficientPermissions", "forbidden", "PERMISSION_DENIED", "appNotAuthorizedToFile", "insufficientFilePermissions":
		return connectors.Wrap(connectors.CodeRejected, cause, "The connected Google account is not allowed to do this, or the app was not given access to this file.")
	case "authError", "UNAUTHENTICATED":
		return connectors.Wrap(connectors.CodeRejected, cause, "Google no longer accepts this connection's sign-in. Reconnect it.")
	case "duplicate", "ALREADY_EXISTS":
		return connectors.Wrap(connectors.CodeRejected, cause, "That item already exists.")
	case "badRequest", "invalid", "INVALID_ARGUMENT", "failedPrecondition", "FAILED_PRECONDITION", "invalidArgument", "required":
		return connectors.Wrap(connectors.CodeBadInput, cause, "Google did not accept the request's values.")
	case "backendError", "UNAVAILABLE", "internalError":
		return connectors.Wrap(connectors.CodeUnavailable, cause, "Google is unavailable right now.")
	}
	return nil
}

// Client returns a client for one API host.
func Client(o Options, conn connectors.Connection, host string, rps float64) *rest.Client {
	c := &rest.Client{HTTP: conn.HTTP, BaseURL: o.Host(host), MapError: MapError, Sleep: o.Sleep}
	if o.Gates != nil {
		c.Gate = o.Gates.For(conn.ID, rps, 10, 4)
	}
	return c
}

// Seg escapes one path segment.
func Seg(s string) string { return url.PathEscape(s) }

// QuoteQuery escapes a value inside a Drive query string literal.
func QuoteQuery(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`)
}

// --- Drive push channels ---------------------------------------------------------

type channelWire struct {
	ID         string `json:"id"`
	Type       string `json:"type,omitempty"`
	Address    string `json:"address,omitempty"`
	Token      string `json:"token,omitempty"`
	Expiration string `json:"expiration,omitempty"`
	ResourceID string `json:"resourceId,omitempty"`
}

// StartPageToken reads the Drive changes cursor for "now".
func StartPageToken(ctx context.Context, c *rest.Client) (string, error) {
	var out struct {
		Token string `json:"startPageToken"`
	}
	if _, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/changes/startPageToken", Query: url.Values{"supportsAllDrives": {"true"}}}, &out); err != nil {
		return "", err
	}
	return out.Token, nil
}

// WatchChanges opens a Drive changes channel. Channels cannot be extended, so
// each renewal opens a new one (with a new id) and stops the old; the channel
// id embeds the expiry so ids stay unique.
func WatchChanges(ctx context.Context, c *rest.Client, trigger string, target connectors.WebhookTarget) (connectors.Subscription, error) {
	token, err := StartPageToken(ctx, c)
	if err != nil {
		return connectors.Subscription{}, err
	}
	in := channelWire{
		ID: target.ID + "-" + strconv.FormatInt(target.Until.Unix(), 36), Type: "web_hook", Address: target.URL, Token: target.Secret,
		Expiration: strconv.FormatInt(target.Until.UnixMilli(), 10),
	}
	var out channelWire
	q := url.Values{"pageToken": {token}, "supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}}
	if _, err := c.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/drive/v3/changes/watch", Query: q, JSON: in, Safe: true}, &out); err != nil {
		return connectors.Subscription{}, err
	}
	ms, _ := strconv.ParseInt(out.Expiration, 10, 64)
	exp := target.Until
	if ms > 0 {
		exp = time.UnixMilli(ms).UTC()
	}
	return connectors.Subscription{ID: target.ID, Trigger: trigger, VendorID: out.ID, ResourceID: out.ResourceID, Resource: "changes", ExpiresAt: exp}, nil
}

// StopChannel stops a channel; one already gone is fine.
func StopChannel(ctx context.Context, c *rest.Client, sub connectors.Subscription) error {
	_, err := c.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/drive/v3/channels/stop", JSON: channelWire{ID: sub.VendorID, ResourceID: sub.ResourceID}, Safe: true}, nil)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return nil
	}
	return err
}

// AcceptChannel authenticates a push notification by its channel token (the
// shared secret we set, compared in constant time) and channel id, before
// anything else. A "sync" message only confirms the channel; any other state
// nudges the changes poll. Drive push bodies are empty; nothing is parsed.
func AcceptChannel(sub connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	if !webhook.EqualSecret(secret, d.Header.Get("X-Goog-Channel-Token")) {
		return connectors.Acceptance{}, webhook.ErrUnverified
	}
	if sub.VendorID != "" && d.Header.Get("X-Goog-Channel-ID") != sub.VendorID {
		return connectors.Acceptance{}, webhook.ErrUnverified
	}
	if d.Header.Get("X-Goog-Resource-State") == "sync" {
		return connectors.Acceptance{Status: http.StatusOK}, nil
	}
	return connectors.Acceptance{Status: http.StatusOK, Nudge: true}, nil
}

// Test reads the signed-in account and one resource.
func Test(ctx context.Context, c *rest.Client, probePath, missing string) (connectors.TestResult, error) {
	_, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: probePath}, nil)
	switch connectors.CodeOf(err) {
	case "":
		return connectors.TestResult{OK: true, Message: "The connection works."}, nil
	case connectors.CodeRejected:
		return connectors.TestResult{Message: missing}, nil
	}
	return connectors.TestResult{}, err
}
