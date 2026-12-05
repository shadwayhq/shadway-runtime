// Package rest is the HTTP client every connector adapter uses. It owns the
// parts of calling a vendor API that must not differ between connectors:
// which failures are retried and how long to wait, per-connection pacing,
// response size ceilings, and the mapping from HTTP outcomes onto the closed
// error set. It never sees credentials; the connection's client attaches
// them.
//
// Retry rule. A request that is safe to repeat (GET, HEAD, PUT, DELETE, or a
// request marked Safe) is retried with backoff on transport errors, 429 and
// 5xx. A request that is not safe to repeat is retried only when the vendor
// certainly did not process it: a 429, or a failure to connect at all. Any
// other failure of such a request after it was sent is unknown_outcome, so
// the caller verifies instead of sending it again.
package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// Defaults for a Client whose fields are zero.
const (
	defaultMaxResponseBytes = 16 << 20
	defaultAttempts         = 4
	defaultBaseDelay        = 250 * time.Millisecond
	defaultMaxDelay         = 8 * time.Second
	// maxRetryAfter caps a vendor's Retry-After so one throttled call cannot
	// hold a worker for minutes; a longer wait is reported as unavailable.
	maxRetryAfter = 30 * time.Second
)

// ErrorMapper turns a vendor error response into a closed-set error. It
// returns nil to fall back to the status mapping.
type ErrorMapper func(status int, header http.Header, body []byte) *connectors.Error

// Client calls one vendor API for one connection.
type Client struct {
	HTTP    *http.Client
	BaseURL string
	// Gate paces requests for the connection; nil means unpaced.
	Gate *Gate
	// MapError refines the status mapping from the vendor's error body.
	MapError ErrorMapper
	// MaxResponseBytes bounds every response body.
	MaxResponseBytes int64
	Attempts         int
	BaseDelay        time.Duration
	MaxDelay         time.Duration
	// Sleep waits between attempts; tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Call is one request.
type Call struct {
	Method string
	// Path is joined to the client's base URL, or used as is when it is an
	// absolute URL (a vendor's next-page link).
	Path  string
	Query url.Values
	// JSON is marshaled as the body when set.
	JSON any
	// Body and ContentType send raw content instead.
	Body        []byte
	ContentType string
	Header      http.Header
	// Safe marks a non-idempotent method as safe to repeat (a search POST).
	Safe bool
	// Unsafe marks an otherwise idempotent method as a one-time effect (an
	// upload PUT that must not land twice), so it is never retried after it
	// may have been sent.
	Unsafe bool
	// Accept lists statuses returned to the caller instead of mapped to an
	// error, such as 409 for a create that treats a conflict as found.
	Accept []int
}

// Response is a completed call.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Decode unmarshals the body into out.
func (r *Response) Decode(out any) error {
	if len(r.Body) == 0 {
		return nil
	}
	if err := json.Unmarshal(r.Body, out); err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The app returned a response that could not be read.")
	}
	return nil
}

// Do performs call and decodes a JSON response into out when out is non-nil.
func (c *Client) Do(ctx context.Context, call Call, out any) (*Response, error) {
	resp, err := c.Send(ctx, call)
	if err != nil {
		return nil, err
	}
	if out != nil {
		if err := resp.Decode(out); err != nil {
			return resp, err
		}
	}
	return resp, nil
}

// Send performs call with the retry rule and returns the raw response.
func (c *Client) Send(ctx context.Context, call Call) (*Response, error) {
	if c.HTTP == nil {
		return nil, connectors.Errorf(connectors.CodeUnavailable, "The connection has no credentials.")
	}
	safe := (call.Safe || idempotentMethod(call.Method)) && !call.Unsafe
	body, contentType, err := encodeBody(call)
	if err != nil {
		return nil, err
	}
	target, err := c.resolve(call.Path, call.Query)
	if err != nil {
		return nil, err
	}
	attempts := c.Attempts
	if attempts <= 0 {
		attempts = defaultAttempts
	}
	var last error
	for attempt := range attempts {
		if attempt > 0 {
			if err := c.sleep(ctx, c.backoff(attempt, last)); err != nil {
				return nil, connectors.Wrap(connectors.CodeUnavailable, err, "The request was canceled.")
			}
		}
		resp, retry, err := c.attempt(ctx, call, target, body, contentType, safe)
		if err == nil {
			return resp, nil
		}
		last = err
		if !retry {
			return resp, unwrapRetry(err)
		}
	}
	return nil, unwrapRetry(last)
}

func unwrapRetry(err error) error {
	var r *retryAfterError
	if errors.As(err, &r) {
		return r.err
	}
	return err
}

// attempt sends once. retry reports whether the failure may be repeated.
func (c *Client) attempt(ctx context.Context, call Call, target string, body []byte, contentType string, safe bool) (*Response, bool, error) {
	if c.Gate != nil {
		release, err := c.Gate.Acquire(ctx)
		if err != nil {
			return nil, false, &connectors.Error{Code: connectors.CodeUnavailable, Message: "The request was canceled while waiting its turn.", Retryable: true, Err: err}
		}
		defer release()
	}
	req, err := http.NewRequestWithContext(ctx, call.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, false, connectors.Wrap(connectors.CodeBadInput, err, "The request could not be built.")
	}
	for k, vs := range call.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	httpResp, err := c.HTTP.Do(req)
	if err != nil {
		// A connector error here came from the connection's own transport
		// (refreshing a token, the broker refusing) before anything was sent.
		var own *connectors.Error
		if errors.As(err, &own) {
			return nil, own.Retryable, own
		}
		return nil, transportRetry(err, safe), transportError(ctx, err, safe)
	}
	defer httpResp.Body.Close()
	limit := c.MaxResponseBytes
	if limit <= 0 {
		limit = defaultMaxResponseBytes
	}
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, limit+1))
	if err != nil {
		return nil, safe, transportError(ctx, err, safe)
	}
	if int64(len(raw)) > limit {
		return nil, false, connectors.Errorf(connectors.CodeUnavailable, "The app's response was larger than %d bytes.", limit)
	}
	resp := &Response{Status: httpResp.StatusCode, Header: httpResp.Header, Body: raw}
	if resp.Status < 300 || accepted(call.Accept, resp.Status) {
		return resp, false, nil
	}
	cerr := c.mapStatus(resp, safe)
	retry := resp.Status == http.StatusTooManyRequests || (safe && resp.Status >= 500)
	if !retry {
		return resp, false, cerr
	}
	if wait, ok := RetryAfter(resp.Header, time.Now()); ok {
		if wait > maxRetryAfter {
			return resp, false, cerr
		}
		return resp, true, &retryAfterError{err: cerr, wait: wait}
	}
	return resp, true, cerr
}

func (c *Client) mapStatus(resp *Response, safe bool) *connectors.Error {
	if c.MapError != nil {
		if mapped := c.MapError(resp.Status, resp.Header, resp.Body); mapped != nil {
			if mapped.Code == connectors.CodeUnavailable && !safe && resp.Status >= 500 {
				mapped.Code = connectors.CodeUnknownOutcome
			}
			return mapped
		}
	}
	return StatusError(resp.Status, safe)
}

// StatusError is the default mapping of an HTTP failure status. For a request
// that is not safe to repeat, a server error means the outcome is unknown.
func StatusError(status int, safe bool) *connectors.Error {
	cause := fmt.Errorf("http status %d", status)
	switch {
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity || status == http.StatusRequestEntityTooLarge:
		return connectors.Wrap(connectors.CodeBadInput, cause, "The app did not accept the request's values.")
	case status == http.StatusUnauthorized:
		return connectors.Wrap(connectors.CodeRejected, cause, "The app no longer accepts this connection's sign-in. Reconnect it.")
	case status == http.StatusForbidden:
		return connectors.Wrap(connectors.CodeRejected, cause, "The connected account is not allowed to do this.")
	case status == http.StatusNotFound || status == http.StatusGone:
		return connectors.Wrap(connectors.CodeNotFound, cause, "The record was not found.")
	case status == http.StatusConflict || status == http.StatusPreconditionFailed:
		return connectors.Wrap(connectors.CodeRejected, cause, "The record changed or already exists.")
	case status == http.StatusTooManyRequests:
		return &connectors.Error{Code: connectors.CodeUnavailable, Message: "The app is rate limiting requests. Try again shortly.", Retryable: true, Err: cause}
	case status >= 500 && !safe:
		return connectors.Wrap(connectors.CodeUnknownOutcome, cause, "The app failed while handling the change, so it may or may not have been made.")
	case status >= 500:
		return connectors.Wrap(connectors.CodeUnavailable, cause, "The app is unavailable right now.")
	}
	return connectors.Wrap(connectors.CodeRejected, cause, "The app refused the request.")
}

func (c *Client) resolve(path string, query url.Values) (string, error) {
	var target string
	switch {
	case strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://"):
		target = path
	case c.BaseURL == "":
		return "", connectors.Errorf(connectors.CodeUnavailable, "The connector has no API address.")
	default:
		target = strings.TrimRight(c.BaseURL, "/") + "/" + strings.TrimLeft(path, "/")
	}
	if len(query) == 0 {
		return target, nil
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", connectors.Wrap(connectors.CodeBadInput, err, "The request address is not valid.")
	}
	q := u.Query()
	for k, vs := range query {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Client) backoff(attempt int, last error) time.Duration {
	var rest *retryAfterError
	if errors.As(last, &rest) {
		return rest.wait
	}
	base, maxDelay := c.BaseDelay, c.MaxDelay
	if base <= 0 {
		base = defaultBaseDelay
	}
	if maxDelay <= 0 {
		maxDelay = defaultMaxDelay
	}
	d := base << (attempt - 1)
	if d > maxDelay || d <= 0 {
		d = maxDelay
	}
	// Full jitter keeps a fleet of retries from arriving together.
	return time.Duration(rand.Int64N(int64(d)) + 1)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryAfterError carries the vendor's requested wait to the next attempt.
type retryAfterError struct {
	err  *connectors.Error
	wait time.Duration
}

func (e *retryAfterError) Error() string { return e.err.Error() }
func (e *retryAfterError) Unwrap() error { return e.err }

// RetryAfter parses a Retry-After header as seconds or an HTTP date.
func RetryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(at.Sub(now), 0), true
	}
	return 0, false
}

func encodeBody(call Call) ([]byte, string, error) {
	if call.JSON != nil {
		raw, err := json.Marshal(call.JSON)
		if err != nil {
			return nil, "", connectors.Wrap(connectors.CodeBadInput, err, "The request values could not be encoded.")
		}
		return raw, "application/json", nil
	}
	return call.Body, call.ContentType, nil
}

func idempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions:
		return true
	}
	return false
}

func accepted(statuses []int, status int) bool {
	for _, s := range statuses {
		if s == status {
			return true
		}
	}
	return false
}

// transportRetry reports whether a transport failure may be repeated: always
// for a safe request, and for an unsafe one only when the connection was
// never made, so nothing was sent.
func transportRetry(err error, safe bool) bool {
	return safe || notDispatched(err)
}

func transportError(ctx context.Context, err error, safe bool) *connectors.Error {
	if ctx.Err() != nil && !safe {
		return connectors.Wrap(connectors.CodeUnknownOutcome, err, "The request was canceled after it was sent, so the change may or may not have been made.")
	}
	if safe || notDispatched(err) {
		return &connectors.Error{Code: connectors.CodeUnavailable, Message: "The app could not be reached.", Retryable: true, Err: err}
	}
	return connectors.Wrap(connectors.CodeUnknownOutcome, err, "The connection to the app failed after the change was sent, so it may or may not have been made.")
}

func notDispatched(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var dns *net.DNSError
	return errors.As(err, &dns)
}
