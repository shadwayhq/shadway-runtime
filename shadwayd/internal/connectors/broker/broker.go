// Package broker is the fallback auth broker for connectors. When this
// deployment has no OAuth client of its own for a vendor (because app
// verification has not cleared, say), a person connects through the broker's
// hosted sign-in and the broker holds the vendor credential. Connectors then
// call the vendor API through the broker's proxy endpoint unchanged: Transport
// rewrites each request into a proxy call, so no connector code knows which
// path it is on, and switching to our own OAuth app is a configuration change.
//
// The broker is currently Composio, the same service the mailbox capability
// uses; this package is a hand-written, stdlib-only client for the four calls
// needed. Proxy calls carry JSON or text bodies only; a binary upload through
// the broker is refused before anything is sent.
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// DefaultBaseURL is the broker API generation this client speaks.
const DefaultBaseURL = "https://backend.composio.dev/api/v3.1"

const (
	maxResponseBytes = 16 << 20
	maxRequestBytes  = 4 << 20
)

// Client is a broker API client for one deployment key.
type Client struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

// Config configures a Client.
type Config struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
}

// New returns a client, or an error when no key is configured.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("broker: api key is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("broker: base url: %w", err)
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{apiKey: cfg.APIKey, baseURL: strings.TrimRight(base, "/"), http: httpClient}, nil
}

// Link is a hosted sign-in session.
type Link struct {
	RedirectURL        string `json:"redirect_url"`
	ConnectedAccountID string `json:"connected_account_id"`
}

// Link starts a hosted sign-in for one workspace. callbackURL is where the
// broker returns the person; it appends status and connected_account_id.
func (c *Client) Link(ctx context.Context, userID, authConfigID, callbackURL string) (Link, error) {
	var out Link
	body := map[string]string{"user_id": userID, "auth_config_id": authConfigID, "callback_url": callbackURL}
	if err := c.call(ctx, http.MethodPost, "/connected_accounts/link", body, &out); err != nil {
		return Link{}, err
	}
	if out.RedirectURL == "" || out.ConnectedAccountID == "" {
		return Link{}, connectors.Errorf(connectors.CodeUnavailable, "The sign-in broker did not start a session.")
	}
	return out, nil
}

// Account is a brokered connection's state.
type Account struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Active reports whether the broker considers the account usable.
func (a Account) Active() bool { return strings.EqualFold(a.Status, "active") }

// Account reads a brokered connection.
func (c *Client) Account(ctx context.Context, id string) (Account, error) {
	var out Account
	if err := c.call(ctx, http.MethodGet, "/connected_accounts/"+url.PathEscape(id), nil, &out); err != nil {
		return Account{}, err
	}
	return out, nil
}

// Delete removes a brokered connection, revoking the broker's credential.
func (c *Client) Delete(ctx context.Context, id string) error {
	err := c.call(ctx, http.MethodDelete, "/connected_accounts/"+url.PathEscape(id), nil, nil)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return nil
	}
	return err
}

type proxyParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	In    string `json:"in"`
}

type proxyRequest struct {
	Endpoint           string          `json:"endpoint"`
	Method             string          `json:"method"`
	ConnectedAccountID string          `json:"connected_account_id"`
	Body               json.RawMessage `json:"body,omitempty"`
	Parameters         []proxyParam    `json:"parameters,omitempty"`
}

type proxyResponse struct {
	Data    json.RawMessage   `json:"data"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
}

// Transport sends each request through the broker's proxy for one account.
type Transport struct {
	Client             *Client
	ConnectedAccountID string
}

// RoundTrip rewrites req into a proxy call and the proxy's answer back into
// the vendor's response, so a connector reads it as if it called directly.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		raw, err := io.ReadAll(io.LimitReader(req.Body, maxRequestBytes+1))
		_ = req.Body.Close()
		if err != nil {
			return nil, connectors.Wrap(connectors.CodeUnavailable, err, "The request body could not be read.")
		}
		if len(raw) > maxRequestBytes {
			return nil, connectors.Errorf(connectors.CodeBadInput, "The content is too large to send through the sign-in broker.")
		}
		body = raw
	}
	preq := proxyRequest{Endpoint: req.URL.String(), Method: req.Method, ConnectedAccountID: t.ConnectedAccountID}
	if len(body) > 0 {
		switch {
		case json.Valid(body):
			preq.Body = body
		case utf8.Valid(body):
			quoted, _ := json.Marshal(string(body))
			preq.Body = quoted
		default:
			return nil, connectors.Errorf(connectors.CodeBadInput, "Binary content cannot be sent through the sign-in broker; connect with this deployment's own sign-in instead.")
		}
	}
	for k, vs := range req.Header {
		if strings.EqualFold(k, "Authorization") {
			continue
		}
		for _, v := range vs {
			preq.Parameters = append(preq.Parameters, proxyParam{Name: k, Value: v, In: "header"})
		}
	}
	var presp proxyResponse
	if err := t.Client.callContext(req.Context(), http.MethodPost, "/tools/execute/proxy", preq, &presp, req.Method); err != nil {
		return nil, err
	}
	header := make(http.Header, len(presp.Headers))
	for k, v := range presp.Headers {
		header.Set(k, v)
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	status := presp.Status
	if status == 0 {
		status = http.StatusOK
	}
	data := presp.Data
	if string(data) == "null" {
		data = nil
	}
	return &http.Response{
		StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status),
		Header: header, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data)),
		Request: req, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}, nil
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	return c.callContext(ctx, method, path, in, out, method)
}

// callContext calls the broker API. vendorMethod is the method of the request
// being relayed, which decides whether a failure after sending leaves the
// outcome unknown.
func (c *Client) callContext(ctx context.Context, method, path string, in, out any, vendorMethod string) error {
	var reader io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return connectors.Wrap(connectors.CodeBadInput, err, "The broker request could not be encoded.")
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The broker address is not valid.")
	}
	req.Header.Set("x-api-key", c.apiKey)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	unsafeWrite := vendorMethod == http.MethodPost || vendorMethod == http.MethodPatch
	if err != nil {
		if unsafeWrite && ctx.Err() == nil {
			return connectors.Wrap(connectors.CodeUnknownOutcome, err, "The sign-in broker failed after the change was sent.")
		}
		return &connectors.Error{Code: connectors.CodeUnavailable, Message: "The sign-in broker could not be reached.", Retryable: true, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The sign-in broker's answer could not be read.")
	}
	if resp.StatusCode >= 300 {
		cause := fmt.Errorf("broker status %d", resp.StatusCode)
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return connectors.Wrap(connectors.CodeNotFound, cause, "The brokered connection was not found. Reconnect the app.")
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return connectors.Wrap(connectors.CodeUnavailable, cause, "This deployment's sign-in broker key was refused.")
		case resp.StatusCode == http.StatusTooManyRequests:
			return &connectors.Error{Code: connectors.CodeUnavailable, Message: "The sign-in broker is rate limiting requests.", Retryable: true, Err: cause}
		case resp.StatusCode >= 500 && unsafeWrite:
			return connectors.Wrap(connectors.CodeUnknownOutcome, cause, "The sign-in broker failed after the change was sent.")
		case resp.StatusCode >= 500:
			return connectors.Wrap(connectors.CodeUnavailable, cause, "The sign-in broker is unavailable.")
		}
		return connectors.Wrap(connectors.CodeRejected, cause, "The sign-in broker refused the request.")
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return connectors.Wrap(connectors.CodeUnavailable, err, "The sign-in broker's answer could not be read.")
	}
	return nil
}
