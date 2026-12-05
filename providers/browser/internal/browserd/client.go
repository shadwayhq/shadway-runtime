// Package browserd is the client for browserd, the Playwright sidecar that
// drives a Steel session by element ref. It runs on the same instance as the
// runtime and is reached over loopback. Standard library only, like the rest
// of the provider module.
package browserd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/secretjson"
)

const (
	// maxResponseBytes bounds any response read. An observation with an
	// on-demand screenshot dominates.
	maxResponseBytes = 16 << 20
	// defaultTimeout outlasts browserd's own longest wait (a 30s navigation
	// plus settling), so browserd reports a timeout as a typed outcome rather
	// than the runtime cutting the connection and guessing.
	defaultTimeout = 60 * time.Second
)

// Wire error codes browserd returns. They mirror browserd/src/wire.ts.
const (
	CodeStaleSnapshot  = "stale_snapshot"
	CodeTargetChanged  = "target_changed"
	CodeTargetGone     = "target_gone"
	CodeUnknownRef     = "unknown_ref"
	CodeNotActionable  = "not_actionable"
	CodeDialogOpen     = "dialog_open"
	CodeNoDialog       = "no_dialog"
	CodeSessionUnknown = "session_unknown"
	CodeLeaseMismatch  = "lease_mismatch"
	CodeBadRequest     = "bad_request"
	CodeTimeout        = "timeout"
	CodeNavigation     = "navigation_failed"
)

// Config assembles a Client.
type Config struct {
	// BaseURL is browserd's loopback address, e.g. http://127.0.0.1:8095.
	BaseURL string
	// Token is the shared secret browserd requires on every call.
	Token string
	// HTTPClient overrides the transport. Nil selects a client with a timeout
	// longer than any browserd-side wait.
	HTTPClient *http.Client
}

// Client is the transport. Safe for concurrent use.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient validates cfg and builds the client.
func NewClient(cfg Config) (*Client, error) {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		return nil, errors.New("browserd: base url is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("browserd: token is required")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	return &Client{baseURL: base, token: cfg.Token, http: httpClient}, nil
}

// APIError is a typed refusal from browserd.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("browserd: %d %s: %s", e.StatusCode, e.Code, e.Message)
}

// UnreachableError means the request never reached browserd: the sidecar is
// down or still starting. Nothing reached the browser, so an act that fails
// this way did not happen.
type UnreachableError struct{ err error }

func (e *UnreachableError) Error() string { return "browserd: unreachable: " + e.err.Error() }
func (e *UnreachableError) Unwrap() error { return e.err }

// Code returns browserd's error code carried by err, or "".
func Code(err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

// IsUnreachable reports whether err means browserd was never reached.
func IsUnreachable(err error) bool {
	var u *UnreachableError
	return errors.As(err, &u)
}

// IsIndeterminate reports whether err leaves an act's effect unknown: the
// request may have reached browserd and the browser, but no answer came back.
// A typed refusal or an unreachable sidecar is definite.
func IsIndeterminate(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || IsUnreachable(err) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500
	}
	return true
}

// Expect is the element digest the guard classified.
type Expect struct {
	Role        string `json:"role"`
	Name        string `json:"name"`
	FrameOrigin string `json:"frame_origin"`
}

// Tab is one open page.
type Tab struct {
	TabID  string `json:"tab_id"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// Dialog is a held alert, confirm, prompt, or beforeunload.
type Dialog struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	TabID   string `json:"tab_id"`
	ActID   string `json:"act_id"`
}

// Observation is one look at the active page.
type Observation struct {
	SnapshotID    string  `json:"snapshot_id"`
	URL           string  `json:"url"`
	Title         string  `json:"title"`
	Tabs          []Tab   `json:"tabs"`
	Tree          string  `json:"tree"`
	TreeHash      string  `json:"tree_hash"`
	ScrollY       int     `json:"scroll_y"`
	Omitted       int     `json:"omitted"`
	Truncated     bool    `json:"truncated"`
	Dialog        *Dialog `json:"dialog,omitempty"`
	PopupFollowed bool    `json:"popup_followed,omitempty"`
	// Screenshot is base64 PNG, set only when asked for.
	Screenshot string `json:"screenshot,omitempty"`
	Settled    bool   `json:"settled"`
	SettleMS   int    `json:"settle_ms"`
}

// Element is browserd's description of one element.
type Element struct {
	Ref         string `json:"ref"`
	Role        string `json:"role"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Href        string `json:"href"`
	Nearby      string `json:"nearby"`
	InForm      bool   `json:"in_form"`
	Method      string `json:"method"`
	Action      string `json:"action"`
	Submits     bool   `json:"submits"`
	Editable    bool   `json:"editable"`
	Visible     bool   `json:"visible"`
	FrameOrigin string `json:"frame_origin"`
}

// DialogAnswer accepts or dismisses the held dialog.
type DialogAnswer struct {
	Action string `json:"action"`
	Text   string `json:"text,omitempty"`
}

// Action is one act. Only the fields for its Kind are read.
type Action struct {
	Kind      string        `json:"kind"`
	ActID     string        `json:"act_id,omitempty"`
	Ref       string        `json:"ref,omitempty"`
	Expect    *Expect       `json:"expect,omitempty"`
	Text      string        `json:"text,omitempty"`
	Submit    bool          `json:"submit,omitempty"`
	Keys      []string      `json:"keys,omitempty"`
	URL       string        `json:"url,omitempty"`
	Values    []string      `json:"values,omitempty"`
	TabID     string        `json:"tab_id,omitempty"`
	Dialog    *DialogAnswer `json:"dialog,omitempty"`
	Direction string        `json:"direction,omitempty"`
	Amount    float64       `json:"amount,omitempty"`
	WaitText  string        `json:"wait_text,omitempty"`
	MS        int           `json:"ms,omitempty"`
}

// Candidate is the one element a harmless re-render put in place of the
// target. Nothing was dispatched to it.
type Candidate struct {
	SnapshotID string  `json:"snapshot_id"`
	Element    Element `json:"element"`
}

// Result is an act's outcome: applied, not_applied, or indeterminate.
type Result struct {
	Outcome     string       `json:"outcome"`
	ErrorCode   string       `json:"error_code,omitempty"`
	Message     string       `json:"message,omitempty"`
	Candidate   *Candidate   `json:"candidate,omitempty"`
	Observation *Observation `json:"observation,omitempty"`
}

// Attach connects browserd to the session's CDP endpoint under lease. A new
// lease supersedes the previous holder's.
func (c *Client) Attach(ctx context.Context, sessionID, lease, cdpURL string) error {
	return c.post(ctx, sessionID, "attach", map[string]any{"lease": lease, "cdp_url": cdpURL}, nil)
}

// Detach disconnects browserd from the session without closing the browser.
func (c *Client) Detach(ctx context.Context, sessionID, lease string) error {
	return c.post(ctx, sessionID, "detach", map[string]any{"lease": lease}, nil)
}

// Observe snapshots the active page. Retry-safe.
func (c *Client) Observe(ctx context.Context, sessionID, lease string, screenshot, sensitive bool) (Observation, error) {
	var out Observation
	err := c.post(ctx, sessionID, "observe", map[string]any{"lease": lease, "screenshot": screenshot, "sensitive": sensitive}, &out)
	return out, err
}

// Describe reads one ref's element from the live snapshot. Retry-safe.
func (c *Client) Describe(ctx context.Context, sessionID, lease, snapshotID, ref string) (Element, error) {
	var out struct {
		Element Element `json:"element"`
	}
	err := c.post(ctx, sessionID, "describe", map[string]any{"lease": lease, "snapshot_id": snapshotID, "ref": ref}, &out)
	return out.Element, err
}

// Act dispatches one act. NOT retry-safe: the caller's step discipline owns
// at-most-once.
func (c *Client) Act(ctx context.Context, sessionID, lease, snapshotID string, action Action, sensitive bool) (Result, error) {
	var out Result
	err := c.post(ctx, sessionID, "act", map[string]any{
		"lease": lease, "snapshot_id": snapshotID, "action": action, "sensitive": sensitive,
	}, &out)
	return out, err
}

// KeepAlive keeps the session from idling out. Retry-safe.
func (c *Client) KeepAlive(ctx context.Context, sessionID, lease string) error {
	return c.post(ctx, sessionID, "keepalive", map[string]any{"lease": lease}, nil)
}

// Frame is one masked replay frame of the active page.
type Frame struct {
	Image  []byte `json:"image"` // base64 on the wire; encoding/json decodes it
	Width  int    `json:"width"`
	Height int    `json:"height"`
	URL    string `json:"url"`
	Title  string `json:"title"`
}

// Frame takes a masked JPEG of the active page's viewport. Retry-safe.
func (c *Client) Frame(ctx context.Context, sessionID, lease string) (Frame, error) {
	var out Frame
	err := c.post(ctx, sessionID, "frame", map[string]any{"lease": lease}, &out)
	return out, err
}

// ReadText returns the active page's (or one ref's) visible text. Retry-safe.
func (c *Client) ReadText(ctx context.Context, sessionID, lease, snapshotID, ref string) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	err := c.post(ctx, sessionID, "read_text", map[string]any{"lease": lease, "snapshot_id": snapshotID, "ref": ref}, &out)
	return out.Text, err
}

// ProtectedFill writes value into the verified field. The value is escaped
// directly into the request body and the body is zeroed after sending.
func (c *Client) ProtectedFill(ctx context.Context, sessionID, lease, snapshotID, ref string, expect Expect, value []byte) (Result, error) {
	head, err := json.Marshal(struct {
		Lease      string `json:"lease"`
		SnapshotID string `json:"snapshot_id"`
		Ref        string `json:"ref"`
		Expect     Expect `json:"expect"`
	}{Lease: lease, SnapshotID: snapshotID, Ref: ref, Expect: expect})
	if err != nil {
		return Result{}, fmt.Errorf("browserd: encode protected_fill: %w", err)
	}
	var b bytes.Buffer
	b.Grow(len(head) + len(value) + 16)
	b.Write(head[:len(head)-1])
	b.WriteString(`,"value":`)
	secretjson.WriteString(&b, value)
	b.WriteByte('}')
	raw := b.Bytes()
	defer clear(raw)

	var out Result
	err = c.send(ctx, sessionID, "protected_fill", raw, &out)
	return out, err
}

func (c *Client) post(ctx context.Context, sessionID, verb string, body, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("browserd: encode %s: %w", verb, err)
	}
	return c.send(ctx, sessionID, verb, raw, out)
}

func (c *Client) send(ctx context.Context, sessionID, verb string, body []byte, out any) error {
	url := c.baseURL + "/v1/sessions/" + sessionID + "/" + verb
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("browserd: build %s: %w", verb, err)
	}
	req.Header.Set("authorization", "Bearer "+c.token)
	req.Header.Set("content-type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return &UnreachableError{err: err}
		}
		return fmt.Errorf("browserd: send %s: %w", verb, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("browserd: read %s: %w", verb, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return &APIError{StatusCode: resp.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("browserd: decode %s: %w", verb, err)
	}
	return nil
}
