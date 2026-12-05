package discovery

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

const composioBaseURL = "https://backend.composio.dev/api/v3.1"

// errMailBadRequest is a request the provider refused as malformed. Callers
// that ask for an optional field can retry without it.
var errMailBadRequest = errors.New("discovery: mailbox request refused as malformed")

// composioProxy calls a provider's own API (Gmail, Microsoft Graph) through
// Composio's proxy, under one connected account's authorization.
type composioProxy struct {
	APIKey             string
	BaseURL            string
	ConnectedAccountID string
	HTTP               *http.Client
}

type proxyParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Type  string `json:"type"`
}

type proxyRequest struct {
	ConnectedAccountID string       `json:"connected_account_id"`
	Endpoint           string       `json:"endpoint"`
	Method             string       `json:"method"`
	Parameters         []proxyParam `json:"parameters,omitempty"`
}

type proxyResponse struct {
	Data   json.RawMessage `json:"data"`
	Status int             `json:"status"`
}

func (p composioProxy) get(ctx context.Context, endpoint string, query, headers map[string]string, out any) error {
	req := proxyRequest{ConnectedAccountID: p.ConnectedAccountID, Endpoint: endpoint, Method: http.MethodGet}
	for k, v := range query {
		req.Parameters = append(req.Parameters, proxyParam{Name: k, Value: v, Type: "query"})
	}
	for k, v := range headers {
		req.Parameters = append(req.Parameters, proxyParam{Name: k, Value: v, Type: "header"})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	base := p.BaseURL
	if base == "" {
		base = composioBaseURL
	}
	client := p.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			// Provider and Composio rate limits clear in seconds; back off
			// rather than fail a read that is otherwise going well.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 500 * time.Millisecond):
			}
		}
		lastErr = p.do(ctx, client, base, body, out)
		if lastErr == nil || !errors.Is(lastErr, errMailTransient) {
			return lastErr
		}
	}
	return lastErr
}

func (p composioProxy) do(ctx context.Context, client *http.Client, base string, body []byte, out any) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/tools/execute/proxy", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.APIKey)
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", errMailTransient, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%w: read: %v", errMailTransient, err)
	}
	if err := statusError(resp.StatusCode); err != nil {
		return err
	}
	var pr proxyResponse
	if err := json.Unmarshal(raw, &pr); err != nil {
		return fmt.Errorf("discovery: decode proxy response: %w", err)
	}
	if pr.Status != 0 {
		if err := statusError(pr.Status); err != nil {
			return err
		}
	}
	if err := json.Unmarshal(pr.Data, out); err != nil {
		return fmt.Errorf("discovery: decode provider response: %w", err)
	}
	return nil
}

func statusError(status int) error {
	switch {
	case status/100 == 2:
		return nil
	case status == http.StatusNotFound:
		return errMailNotFound
	case status == http.StatusBadRequest:
		return fmt.Errorf("%w: http %d", errMailBadRequest, status)
	case status == http.StatusTooManyRequests || status/100 == 5:
		return fmt.Errorf("%w: http %d", errMailTransient, status)
	default:
		return fmt.Errorf("%w: http %d", errMailUnavailable, status)
	}
}
