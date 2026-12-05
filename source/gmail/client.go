package gmail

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

// defaultBaseURL is Composio's v3.1 API endpoint. Tests point it at a fake
// backend. It is unexported to mirror the exa client; nothing outside the
// package constructs a client directly.
const defaultBaseURL = "https://backend.composio.dev/api/v3.1"

const (
	maxRequestBodyBytes  = 256 << 10
	maxResponseBodyBytes = 16 << 20
)

// errTransient marks a failure a later retry might clear (a 5xx, a 429, a
// transport error); errRejected marks a definitive refusal (a 4xx). The adapter
// keeps these internal: a fetch miss is signalled by Composio's per-call
// success flag, not by the transport, and maps to source.ErrNotFound there.
var (
	errTransient = errors.New("gmail: transient backend failure")
	errRejected  = errors.New("gmail: request rejected")
)

// client is the minimal Composio REST client the Gmail adapter needs. It owns
// exactly one primitive, executeTool, which runs a Composio tool by slug; the
// adapter builds the Gmail-specific arguments. It is stdlib-only so the adapter
// stays inside the core module's dependency boundary and does not reach into
// providers/mailbox, which is a separate module with an internal client.
type client struct {
	apiKey  string
	baseURL string
	// version pins the Composio tool version when the deployment needs a
	// specific one; empty lets Composio pick the current version per tool.
	version string
	http    *http.Client
}

func newClient(apiKey, baseURL string, httpClient *http.Client) (*client, error) {
	if apiKey == "" {
		return nil, errors.New("gmail: api key is required")
	}
	base := baseURL
	if base == "" {
		base = defaultBaseURL
	}
	if _, err := url.Parse(base); err != nil {
		return nil, fmt.Errorf("gmail: invalid base url: %w", err)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &client{apiKey: apiKey, baseURL: strings.TrimRight(base, "/"), http: httpClient}, nil
}

// executeRequest is one Composio tool invocation. UserID and ConnectedAccountID
// name the delegated principal the tool acts as: Composio runs the Gmail call
// against that connected account's own authorization, which is the first access
// gate. Arguments is the tool's own parameter object.
type executeRequest struct {
	UserID             string         `json:"user_id,omitempty"`
	ConnectedAccountID string         `json:"connected_account_id,omitempty"`
	Version            string         `json:"version,omitempty"`
	Arguments          map[string]any `json:"arguments"`
}

// executeResponse is Composio's tool-execution envelope. Data is the tool's own
// result object; Successful is false when the tool ran but failed (a missing
// message, a permission denial), which the adapter reads before trusting Data.
type executeResponse struct {
	Data       map[string]any  `json:"data"`
	Error      json.RawMessage `json:"error"`
	Successful bool            `json:"successful"`
	LogID      string          `json:"log_id"`
}

func (c *client) executeTool(ctx context.Context, slug string, req executeRequest) (executeResponse, error) {
	if req.Version == "" {
		req.Version = c.version
	}
	var resp executeResponse
	if err := c.do(ctx, "/tools/execute/"+slug, req, &resp); err != nil {
		return executeResponse{}, err
	}
	return resp, nil
}

func (c *client) do(ctx context.Context, path string, reqBody, out any) error {
	buf, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("gmail: marshal request: %w", err)
	}
	if len(buf) > maxRequestBodyBytes {
		return fmt.Errorf("%w: request exceeds size limit", errRejected)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(buf))
	if err != nil {
		return fmt.Errorf("gmail: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-api-key", c.apiKey)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", errTransient, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return fmt.Errorf("%w: read response: %v", errTransient, err)
	}
	if resp.StatusCode/100 != 2 {
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5 {
			return fmt.Errorf("%w: http %d", errTransient, resp.StatusCode)
		}
		return fmt.Errorf("%w: http %d", errRejected, resp.StatusCode)
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("gmail: decode response: %w", err)
	}
	return nil
}
