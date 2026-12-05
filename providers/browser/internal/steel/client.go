// Package steel is the hand-written Steel Cloud client — sessions and the
// computer-action API — kept internal so nothing vendor-specific escapes the
// provider. Standard library only; the wire contract is small and stable
// enough to own directly.
package steel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultBaseURL = "https://api.steel.dev"
	// maxResponseBytes bounds any response read. Screenshots dominate: a PNG of
	// a 1280x800 page fits comfortably; anything larger is refused, not slurped.
	maxResponseBytes = 16 << 20
	defaultTimeout   = 60 * time.Second
)

// Config assembles a Client.
type Config struct {
	// APIKey is the Steel API key, sent as the steel-api-key header.
	APIKey string
	// BaseURL overrides the endpoint (tests). Empty selects production.
	BaseURL string
	// ConnectURL overrides the CDP websocket endpoint (tests). Empty selects
	// production.
	ConnectURL string
	// HTTPClient overrides the transport. Nil selects a client with a sane
	// timeout.
	HTTPClient *http.Client
}

// Client is the transport. Safe for concurrent use.
type Client struct {
	apiKey     string
	baseURL    string
	connectURL string
	http       *http.Client
}

// NewClient validates cfg and builds the client. A missing key is a wiring
// error surfaced at startup, never a failed first request.
func NewClient(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("steel: api key is required")
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = defaultBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTimeout}
	}
	connect := strings.TrimRight(cfg.ConnectURL, "/")
	if connect == "" {
		connect = defaultConnectURL
	}
	return &Client{apiKey: cfg.APIKey, baseURL: base, connectURL: connect, http: httpClient}, nil
}

// APIError is a non-2xx response, carrying the status for classification.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("steel: %d: %s", e.StatusCode, e.Message)
}

// DefiniteError marks a failure whose effect is known NOT to have taken: a
// definitive 4xx, or a 2xx carrying an action-level error (the vendor received
// the action and refused it). It is the opposite of indeterminate — safe to
// treat as "did not happen" rather than "maybe happened".
type DefiniteError struct{ err error }

func (e *DefiniteError) Error() string { return e.err.Error() }
func (e *DefiniteError) Unwrap() error { return e.err }

// definite wraps err as a known non-effect.
func definite(err error) error { return &DefiniteError{err: err} }

// IsIndeterminate reports whether err leaves the request's effect unknown: the
// request may have reached Steel (timeout, connection loss, ambiguous 5xx), so
// a non-idempotent call must not be blindly retried. A definitive failure — a
// 4xx or an action-level refusal — is NOT indeterminate.
func IsIndeterminate(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var def *DefiniteError
	if errors.As(err, &def) {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 500
	}
	// Transport-level failure after the request may have been sent.
	return true
}

// Status returns the HTTP status carried by err, or 0 for transport errors.
func Status(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

// do sends one JSON request and decodes the response into out (skipped when
// out is nil). An out of type *[]byte receives the raw body undecoded, for
// the few endpoints that answer in another format.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("steel: encode %s %s: %w", method, path, err)
		}
		if _, sensitive := body.(interface{ clearEncodedJSON() }); sensitive {
			defer func() {
				for i := range raw {
					raw[i] = 0
				}
			}()
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return fmt.Errorf("steel: build %s %s: %w", method, path, err)
	}
	req.Header.Set("steel-api-key", c.apiKey)
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("steel: send %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("steel: read %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{StatusCode: resp.StatusCode, Message: errorMessage(raw)}
	}
	if out == nil {
		return nil
	}
	if body, ok := out.(*[]byte); ok {
		*body = raw
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("steel: decode %s %s: %w", method, path, err)
	}
	return nil
}

func errorMessage(raw []byte) string {
	var env struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil {
		if env.Message != "" {
			return env.Message
		}
		if env.Error != "" {
			return env.Error
		}
	}
	msg := strings.TrimSpace(string(raw))
	if len(msg) > 512 {
		msg = msg[:512]
	}
	return msg
}
