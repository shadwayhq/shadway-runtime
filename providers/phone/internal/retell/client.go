// Package retell is the phone provider's execution backend: a hand-written
// client for the Retell REST API, its webhook signature scheme, and the typed
// error taxonomy the channel branches on. It is internal BY DESIGN: the
// provider's public surface is vendor-free, and this package is the part that
// gets deleted or swapped if the provider moves to another calling backend —
// nothing outside the module can grow a dependency on it in the meantime.
//
// The client is stdlib-only on purpose. The API surface the provider needs is a
// handful of endpoints; a vendor SDK dependency would be one more thing to
// unwind at exit, and this module's go.mod promises core-SDK + stdlib only.
package retell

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

// DefaultBaseURL is Retell's API endpoint. Overridable for tests (the fake
// backend) and for pinning during an API migration.
const DefaultBaseURL = "https://api.retellai.com"

const (
	maxRequestBodyBytes  = 256 << 10
	maxResponseBodyBytes = 4 << 20
)

// ErrRequestTooLarge is a definitive local refusal: no HTTP request was sent,
// so a non-idempotent effect cannot have landed.
var ErrRequestTooLarge = errors.New("phone: retell api request exceeds size limit")

// Config configures one Client. APIKey is the deployment's Retell key —
// construction-time material that never rides in a task, a Result, or an error
// string.
type Config struct {
	APIKey  string
	BaseURL string // DefaultBaseURL when empty
	// HTTPClient overrides the default client (30s timeout). Injected for tests;
	// production keeps the default.
	HTTPClient *http.Client
}

// Client is a minimal, deliberately incomplete Retell client: exactly the calls
// the provider makes, nothing speculative.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// NewClient validates cfg and returns a ready client.
func NewClient(cfg Config) (*Client, error) {
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("phone: invalid retell base url: %w", err)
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

// HTTPError is a non-2xx Retell response. Status drives the
// definitive-vs-indeterminate split; Message is truncated diagnostic text and
// never contains our own key material.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("phone: retell api status %d: %s", e.Status, e.Message)
}

// IsIndeterminate reports whether err leaves the EFFECT of the call unknown: the
// request may have been applied even though we did not get a clean answer. True
// for transport failures (timeout, connection loss, cancelled context) and 5xx
// statuses (the server may have acted before failing). False for 4xx and 429:
// the request was rejected, the effect certainly did not happen.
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

// IsNotFound reports Retell's 404 — a call or number the account does not hold.
func IsNotFound(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound
}

// Status returns the HTTP status of a *HTTPError, or 0 for a transport error.
func Status(err error) int {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status
	}
	return 0
}

// do is the one HTTP path: optional JSON in (nil skips the body), JSON out (nil
// skips decoding), Authorization attached from apiKey, non-2xx mapped to
// *HTTPError. A 204 with no body decodes to nothing.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var reqBody io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("phone: encode request: %w", err)
		}
		if len(payload) > maxRequestBodyBytes {
			return fmt.Errorf("%w: got %d bytes, limit %d", ErrRequestTooLarge, len(payload), maxRequestBodyBytes)
		}
		// A body that carries protected bytes is zeroed once the request is done, so
		// the encoded copy does not outlive the call that needed it.
		if _, sensitive := in.(interface{ clearEncodedJSON() }); sensitive {
			defer func() {
				for i := range payload {
					payload[i] = 0
				}
			}()
		}
		reqBody = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("phone: build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.apiKey == "" {
		return errors.New("phone: no retell api key available for request")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		// The transport error may embed the URL; it never embeds the key.
		return fmt.Errorf("phone: retell api request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newHTTPError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("phone: read response: %w", err)
	}
	if len(body) > maxResponseBodyBytes {
		return fmt.Errorf("phone: retell api response exceeds %d-byte limit", maxResponseBodyBytes)
	}
	if out == nil || len(body) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("phone: decode response: %w", err)
	}
	return nil
}

// errorEnvelope is Retell's error body shape.
type errorEnvelope struct {
	Message string `json:"message"`
	Error   string `json:"error"`
}

// newHTTPError builds a classified error from a non-2xx response.
func newHTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	var env errorEnvelope
	_ = json.Unmarshal(body, &env)
	msg := env.Message
	if msg == "" {
		msg = env.Error
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	return &HTTPError{Status: resp.StatusCode, Message: msg}
}
