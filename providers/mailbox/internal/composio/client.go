// Package composio is the mailbox provider's current execution backend: a
// hand-written client for the vendor's tool-execution REST API, its webhook
// signature scheme, and the two mailbox toolkits the provider speaks through
// it. It is internal BY DESIGN: the provider's public surface is vendor-free,
// and this package is the part that gets deleted when the provider moves to
// direct mailbox APIs — nothing outside the module can grow a dependency on
// it in the meantime.
//
// The client is stdlib-only on purpose. The API surface the provider needs is
// five endpoints; a vendor SDK dependency would be one more thing to unwind at
// exit, and this module's go.mod promises core-SDK + stdlib only.
package composio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is the vendor's current API generation. Overridable for
// tests (the fake backend) and for pinning during an API migration.
const DefaultBaseURL = "https://backend.composio.dev/api/v3.1"

// Config configures one Client. APIKey is the project key — construction-time
// material that never rides in a task, a Result, or an error string.
type Config struct {
	APIKey  string
	BaseURL string // DefaultBaseURL when empty
	// ToolkitVersions overrides the pinned per-toolkit tool versions
	// (see versions.go). Keyed by toolkit name ("gmail", "outlook").
	ToolkitVersions map[string]string
	// HTTPClient overrides the default client (30s timeout). Injected for
	// tests; production keeps the default.
	HTTPClient *http.Client
}

// Client is a minimal, deliberately incomplete API client: exactly the calls
// the provider makes, nothing speculative.
type Client struct {
	apiKey   string
	baseURL  string
	versions map[string]string
	http     *http.Client
}

const (
	maxRequestBodyBytes  = 512 << 10
	maxResponseBodyBytes = 8 << 20
)

// ErrRequestTooLarge is a definitive local refusal: no HTTP request was sent,
// so a non-idempotent effect cannot have landed.
var ErrRequestTooLarge = errors.New("mailbox: vendor api request exceeds size limit")

// NewClient validates cfg and returns a ready client.
func NewClient(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("mailbox: vendor api key is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("mailbox: invalid base url: %w", err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	versions := make(map[string]string, len(defaultToolkitVersions))
	maps.Copy(versions, defaultToolkitVersions)
	maps.Copy(versions, cfg.ToolkitVersions)
	return &Client{
		apiKey:   cfg.APIKey,
		baseURL:  strings.TrimRight(base, "/"),
		versions: versions,
		http:     httpClient,
	}, nil
}

// Version returns the pinned tool version for a toolkit ("" = unpinned, which
// the API treats as latest — never ship that; versions.go pins every toolkit
// the provider speaks).
func (c *Client) Version(toolkit string) string { return c.versions[toolkit] }

// ExecuteRequest is the tool-execution envelope. ConnectedAccountID selects
// the end user's mailbox connection; UserID is the tenant-side identity it
// was created under. Version pins the toolkit's dated schema revision so a
// vendor-side tool change cannot silently alter our wire contract.
type ExecuteRequest struct {
	UserID             string         `json:"user_id,omitempty"`
	ConnectedAccountID string         `json:"connected_account_id,omitempty"`
	Version            string         `json:"version,omitempty"`
	Arguments          map[string]any `json:"arguments"`
}

// ExecuteResponse is the tool-execution result. Successful false with an
// error payload is a DEFINITIVE vendor-side failure (the call round-tripped);
// transport-level trouble surfaces as a Go error from ExecuteTool instead.
type ExecuteResponse struct {
	Data       map[string]any  `json:"data"`
	Error      json.RawMessage `json:"error"`
	Successful bool            `json:"successful"`
	LogID      string          `json:"log_id"`
}

// ErrorText renders the error payload for logs and evidence strings. The
// vendor's shape varies (string or object), so it is kept raw and rendered on
// demand.
func (r ExecuteResponse) ErrorText() string {
	if len(r.Error) == 0 || string(r.Error) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(r.Error, &s); err == nil {
		return s
	}
	return string(r.Error)
}

// ExecuteTool runs one tool for one connected account.
func (c *Client) ExecuteTool(ctx context.Context, slug string, req ExecuteRequest) (ExecuteResponse, error) {
	var resp ExecuteResponse
	if err := c.post(ctx, "/tools/execute/"+url.PathEscape(slug), req, &resp); err != nil {
		return ExecuteResponse{}, err
	}
	return resp, nil
}

// LinkRequest starts a hosted account-connection session for one end user.
// The auth config selects the toolkit and the OAuth app (managed or custom);
// the API has no separate toolkit field and refuses a request without one.
type LinkRequest struct {
	UserID       string `json:"user_id"`
	AuthConfigID string `json:"auth_config_id"`
	// CallbackURL is where the hosted page sends the user after consent.
	// Omitted, the vendor shows its own completion page.
	CallbackURL string `json:"callback_url,omitempty"`
}

// LinkResponse carries the URL the end user is redirected to and the
// connection the session will produce, in the shape
// POST /connected_accounts/link actually returns.
type LinkResponse struct {
	RedirectURL        string `json:"redirect_url"`
	LinkToken          string `json:"link_token"`
	ExpiresAt          string `json:"expires_at"`
	ConnectedAccountID string `json:"connected_account_id"`
}

// LinkAccount creates a hosted auth-link session.
func (c *Client) LinkAccount(ctx context.Context, req LinkRequest) (LinkResponse, error) {
	var resp LinkResponse
	if err := c.post(ctx, "/connected_accounts/link", req, &resp); err != nil {
		return LinkResponse{}, err
	}
	return resp, nil
}

// TriggerUpsertRequest enables (or re-configures) one trigger instance for
// one connected account. Upsert semantics make enablement idempotent. UserID
// is the identity the connection was created under; projects with 2FA
// enabled reject an upsert that omits it, so it is always sent.
type TriggerUpsertRequest struct {
	ConnectedAccountID string         `json:"connected_account_id"`
	UserID             string         `json:"user_id,omitempty"`
	TriggerConfig      map[string]any `json:"trigger_config,omitempty"`
}

// TriggerUpsertResponse identifies the trigger instance.
type TriggerUpsertResponse struct {
	TriggerID string `json:"trigger_id"`
}

// UpsertTrigger enables the named trigger for a connected account.
func (c *Client) UpsertTrigger(ctx context.Context, slug string, req TriggerUpsertRequest) (TriggerUpsertResponse, error) {
	var resp TriggerUpsertResponse
	if err := c.post(ctx, "/trigger_instances/"+url.PathEscape(slug)+"/upsert", req, &resp); err != nil {
		return TriggerUpsertResponse{}, err
	}
	return resp, nil
}

// ConnectedAccount is a connected account's current backend state, read for
// health checks and connection repair. Fields are extracted tolerantly; a
// backend spelling drift leaves the affected field empty rather than failing.
type ConnectedAccount struct {
	ID      string
	Status  string
	Toolkit string
	UserID  string
}

// GetConnection reads a connected account's current state. A 404 surfaces as
// an *HTTPError the caller can classify (a released account is gone, not
// failed).
//
// GET /connected_accounts/{id} answers with the account at the top level:
// `id`, `status`, `toolkit: {slug}`, and a `user_id` the vendor has
// deprecated (it may stop being returned; callers must not depend on it).
func (c *Client) GetConnection(ctx context.Context, connectionID string) (ConnectedAccount, error) {
	var obj map[string]any
	if err := c.do(ctx, http.MethodGet, "/connected_accounts/"+url.PathEscape(connectionID), nil, &obj); err != nil {
		return ConnectedAccount{}, err
	}
	toolkit := str(obj, "toolkit")
	if nested, ok := obj["toolkit"].(map[string]any); ok {
		toolkit = str(nested, "slug")
	}
	return ConnectedAccount{
		ID:      str(obj, "id"),
		Status:  str(obj, "status"),
		Toolkit: toolkit,
		UserID:  str(obj, "user_id"),
	}, nil
}

// DeleteConnection removes a connected account. A 404 is treated as success:
// the account is already gone, which is the intended end state.
func (c *Client) DeleteConnection(ctx context.Context, connectionID string) error {
	err := c.do(ctx, http.MethodDelete, "/connected_accounts/"+url.PathEscape(connectionID), nil, nil)
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// HTTPError is a non-2xx API response. Status drives the
// definitive-vs-indeterminate split (see [IsIndeterminate]); Body is
// truncated diagnostic text and never contains our own key material.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("mailbox: vendor api status %d: %s", e.Status, e.Body)
}

// ToolError is a definitive vendor-side tool failure: the call round-tripped
// and the vendor reported successful=false. The effect certainly did not
// happen, so it is never indeterminate.
type ToolError struct {
	Slug   string
	Detail string
}

func (e *ToolError) Error() string {
	return fmt.Sprintf("mailbox: tool %s failed: %s", e.Slug, e.Detail)
}

// IsIndeterminate reports whether err leaves the EFFECT of the call unknown:
// the request may have been applied even though we did not get a clean
// answer. True for transport failures (timeout, connection loss, cancelled
// context — the request may have reached the server) and 5xx statuses (the
// server may have acted before failing). False for 4xx and [ToolError]: the
// request was rejected, the effect certainly did not happen. This is the
// channel's input for Result.Indeterminate, which is what routes ambiguity to
// the reconciler instead of a blind retry.
func IsIndeterminate(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRequestTooLarge) {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status >= 500
	}
	var toolErr *ToolError
	return !errors.As(err, &toolErr)
}

// post issues a JSON-body request. It is the mutating verb; reads and deletes
// go through [Client.do] with no body.
func (c *Client) post(ctx context.Context, path string, in, out any) error {
	return c.do(ctx, http.MethodPost, path, in, out)
}

// do is the one HTTP path: optional JSON in (nil skips the body), JSON out,
// x-api-key attached, non-2xx mapped to *HTTPError with a truncated body.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var reqBody io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("mailbox: encode request: %w", err)
		}
		if len(payload) > maxRequestBodyBytes {
			return fmt.Errorf("%w: got %d bytes, limit %d", ErrRequestTooLarge, len(payload), maxRequestBodyBytes)
		}
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("mailbox: build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		// The transport error may embed the URL; it never embeds the key.
		return fmt.Errorf("mailbox: vendor api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &HTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("mailbox: read response: %w", err)
	}
	if len(body) > maxResponseBodyBytes {
		// The request reached the backend, so for sends this is effect-unknown;
		// IsIndeterminate deliberately classifies this ordinary protocol error as
		// true and routes it through reconciliation.
		return fmt.Errorf("mailbox: vendor api response exceeds %d-byte limit", maxResponseBodyBytes)
	}
	if out == nil || len(body) == 0 {
		// A verb with no response body to decode (a delete, or an empty 2xx).
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("mailbox: decode response: %w", err)
	}
	return nil
}
