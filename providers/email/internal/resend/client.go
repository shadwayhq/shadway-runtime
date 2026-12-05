// Package resend is the email provider's execution backend: a hand-written
// client for the Resend REST API, its Svix webhook signature scheme, and the
// typed error taxonomy the channel branches on. It is internal BY DESIGN: the
// provider's public surface is vendor-free, and this package is the part that
// gets deleted or swapped if the provider moves to another mail backend —
// nothing outside the module can grow a dependency on it in the meantime.
//
// The client is stdlib-only on purpose. The API surface the provider needs is a
// handful of endpoints; a vendor SDK dependency would be one more thing to
// unwind at exit, and this module's go.mod promises core-SDK + stdlib only.
package resend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is Resend's API endpoint. Overridable for tests (the fake
// backend) and for pinning during an API migration.
const DefaultBaseURL = "https://api.resend.com"

const (
	maxRequestBodyBytes  = 256 << 10
	maxResponseBodyBytes = 4 << 20
)

// Resend error names the channel branches on. Resend returns a JSON body with a
// stable "name" field; these are the values whose handling differs from a
// generic 4xx. Kept as constants so the branch points read clearly and a
// vendor rename is a one-line change.
const (
	// ErrNameInvalidIdempotent: the idempotency key was reused with a DIFFERENT
	// payload. Definitive integrity failure — never adopt or retry.
	ErrNameInvalidIdempotent = "invalid_idempotent_request"
	// ErrNameConcurrentIdempotent: a request with this key is still in flight.
	// Retryable — the first request will settle the outcome.
	ErrNameConcurrentIdempotent = "concurrent_idempotent_requests"
	// ErrNameRateLimit is Resend's throttle response name (paired with 429).
	ErrNameRateLimit = "rate_limit_exceeded"
)

// ErrRequestTooLarge is a definitive local refusal: no HTTP request was sent,
// so a non-idempotent effect cannot have landed.
var ErrRequestTooLarge = errors.New("email: resend api request exceeds size limit")

// Config configures one Client. APIKey is the deployment's platform key —
// construction-time material that never rides in a task, a Result, or an error
// string. A per-task BYO key is passed to individual calls instead.
type Config struct {
	APIKey  string
	BaseURL string // DefaultBaseURL when empty
	// HTTPClient overrides the default client (30s timeout). Injected for
	// tests; production keeps the default.
	HTTPClient *http.Client
}

// Client is a minimal, deliberately incomplete Resend client: exactly the
// calls the provider makes, nothing speculative.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// NewClient validates cfg and returns a ready client. An empty APIKey is
// allowed: a deployment may run purely on per-task BYO keys, and every call
// requires a usable key at call time regardless.
func NewClient(cfg Config) (*Client, error) {
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("email: invalid resend base url: %w", err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		apiKey:  cfg.APIKey,
		baseURL: strings.TrimRight(base, "/"),
		http:    httpClient,
	}, nil
}

// HTTPError is a non-2xx Resend response. Status drives the
// definitive-vs-indeterminate split; Name is Resend's stable error identifier
// (see the ErrName* constants) that the channel branches on; Message is
// truncated diagnostic text and never contains our own key material.
type HTTPError struct {
	Status  int
	Name    string
	Message string
}

func (e *HTTPError) Error() string {
	if e.Name != "" {
		return fmt.Sprintf("email: resend api status %d (%s): %s", e.Status, e.Name, e.Message)
	}
	return fmt.Sprintf("email: resend api status %d: %s", e.Status, e.Message)
}

// IsIndeterminate reports whether err leaves the EFFECT of the call unknown:
// the request may have been applied even though we did not get a clean answer.
// True for transport failures (timeout, connection loss, cancelled context) and
// 5xx statuses (the server may have acted before failing). False for 4xx and
// 429: the request was rejected, the effect certainly did not happen.
func IsIndeterminate(err error) bool {
	if err == nil || errors.Is(err, ErrRequestTooLarge) {
		return false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status >= 500
	}
	return true
}

// IsRateLimited reports a 429 throttle. No effect happened; the caller may back
// off and retry.
func IsRateLimited(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusTooManyRequests
}

// IsIdempotencyMismatch reports Resend's definitive 409: the key was reused
// with a different payload. Integrity failure — never adopt or retry.
func IsIdempotencyMismatch(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.Status == http.StatusConflict && httpErr.Name == ErrNameInvalidIdempotent
}

// IsConcurrentIdempotent reports Resend's retryable 409: a request with this
// key is still in flight. The caller should retry later, not adopt.
func IsConcurrentIdempotent(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) &&
		httpErr.Status == http.StatusConflict && httpErr.Name == ErrNameConcurrentIdempotent
}

// errorEnvelope is Resend's error body shape.
type errorEnvelope struct {
	StatusCode int    `json:"statusCode"`
	Name       string `json:"name"`
	Message    string `json:"message"`
}

// do is the one HTTP path: optional JSON in (nil skips the body), JSON out
// (nil skips decoding), Authorization attached from apiKey (or an override),
// extra headers applied, non-2xx mapped to *HTTPError with a parsed name.
func (c *Client) do(ctx context.Context, method, path, apiKey string, headers map[string]string, in, out any) error {
	var reqBody io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("email: encode request: %w", err)
		}
		if len(payload) > maxRequestBodyBytes {
			return fmt.Errorf("%w: got %d bytes, limit %d", ErrRequestTooLarge, len(payload), maxRequestBodyBytes)
		}
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("email: build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	key := apiKey
	if key == "" {
		key = c.apiKey
	}
	if key == "" {
		return errors.New("email: no resend api key available for request")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// The transport error may embed the URL; it never embeds the key.
		return fmt.Errorf("email: resend api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newHTTPError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("email: read response: %w", err)
	}
	if len(body) > maxResponseBodyBytes {
		return fmt.Errorf("email: resend api response exceeds %d-byte limit", maxResponseBodyBytes)
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("email: decode response: %w", err)
	}
	return nil
}

// newHTTPError builds a classified error from a non-2xx response, parsing
// Resend's error envelope for the name the channel branches on.
func newHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	var env errorEnvelope
	_ = json.Unmarshal(body, &env)
	msg := env.Message
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &HTTPError{Status: resp.StatusCode, Name: env.Name, Message: msg}
}
