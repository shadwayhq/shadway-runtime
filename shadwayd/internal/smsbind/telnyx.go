package smsbind

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
)

// defaultBaseURL is Telnyx's API root.
const defaultBaseURL = "https://api.telnyx.com"

const maxResponseBodyBytes = 1 << 20

// telnyxClient adapts the Telnyx messages API to the provider's [sms.Client].
// It holds the deployment key; the per-resource credential only carries the
// routing identity (a from number, or empty for messaging-profile routing).
type telnyxClient struct {
	apiKey  string
	baseURL string
	http    *http.Client
}

var _ sms.Client = (*telnyxClient)(nil)

func newTelnyxClient(cfg Config) (*telnyxClient, error) {
	if cfg.TelnyxAPIKey == "" {
		return nil, fmt.Errorf("API key is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = defaultBaseURL
	}
	return &telnyxClient{
		apiKey: cfg.TelnyxAPIKey, baseURL: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: 30 * time.Second},
	}, nil
}

// messagePayload is the subset of Telnyx's message object both send and get
// return. Delivery status lives per recipient; a single-recipient send reads
// the first entry.
type messagePayload struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Parts *int64 `json:"parts"`
	Cost  *struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	} `json:"cost"`
	From struct {
		PhoneNumber string `json:"phone_number"`
	} `json:"from"`
	To []struct {
		Status      string `json:"status"`
		PhoneNumber string `json:"phone_number"`
	} `json:"to"`
}

func (p messagePayload) message() sms.Message {
	status := "queued"
	if len(p.To) > 0 && p.To[0].Status != "" {
		status = p.To[0].Status
	}
	message := sms.Message{ID: p.ID, Status: status, Type: p.Type, From: p.From.PhoneNumber,
		EvidenceRef: "sms://message/" + p.ID}
	if len(p.To) > 0 {
		message.To = p.To[0].PhoneNumber
	}
	if p.Parts != nil {
		message.Parts = *p.Parts
	}
	if p.Cost != nil && p.Cost.Currency == "USD" {
		amount, ok := new(big.Rat).SetString(p.Cost.Amount)
		if ok && amount.Sign() >= 0 {
			amount.Mul(amount, big.NewRat(1_000_000_000, 1))
			if amount.IsInt() && amount.Num().IsInt64() {
				nanos := amount.Num().Int64()
				message.CostNanoUSD = &nanos
			}
		}
	}
	return message
}

// Send posts one SMS from the sealed credential's pinned number. A global
// messaging profile cannot safely choose among numbers used by multiple tenants.
// Telnyx has no idempotency key; the provider already reports a
// failed send as indeterminate, which is the honest signal for a retry layer.
func (c *telnyxClient) Send(ctx context.Context, creds shadway.Credentials, req sms.SendRequest) (sms.Message, error) {
	from := creds.Ref
	if from == "" {
		return sms.Message{}, fmt.Errorf("smsbind: tenant-bound sender is required")
	}
	body := struct {
		From string `json:"from,omitempty"`
		To   string `json:"to"`
		Text string `json:"text"`
		Type string `json:"type"`
	}{From: from, To: req.To, Text: req.Body, Type: "SMS"}
	var out struct {
		Data messagePayload `json:"data"`
	}
	if err := c.do(ctx, http.MethodPost, "/v2/messages", body, &out); err != nil {
		return sms.Message{}, err
	}
	return out.Data.message(), nil
}

// GetMessage reads delivery status for a sent message.
func (c *telnyxClient) GetMessage(ctx context.Context, _ shadway.Credentials, id string) (sms.Message, error) {
	var out struct {
		Data messagePayload `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/messages/"+url.PathEscape(id), nil, &out); err != nil {
		return sms.Message{}, err
	}
	return out.Data.message(), nil
}

// do is the one HTTP path: JSON body in (nil skips it), JSON out, bearer auth.
func (c *telnyxClient) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("smsbind: encode request: %w", err)
		}
		reader = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("smsbind: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("smsbind: telnyx api request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		se := &statusError{code: resp.StatusCode, msg: errorMessage(raw)}
		if errorCode(raw) == blockRuleCode {
			se.cause = sms.ErrRecipientOptedOut
		}
		return se
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("smsbind: read response: %w", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("smsbind: decode response: %w", err)
	}
	return nil
}

// statusError is a non-2xx Telnyx response. cause, when set, is the
// vendor-neutral meaning of the failure callers match with errors.Is.
type statusError struct {
	code  int
	msg   string
	cause error
}

func (e *statusError) Error() string {
	return fmt.Sprintf("smsbind: telnyx api status %d: %s", e.code, e.msg)
}

func (e *statusError) Unwrap() error { return e.cause }

// blockRuleCode is Telnyx's refusal to send to a number that opted out of the
// sending number (or its messaging profile) with STOP.
const blockRuleCode = "40300"

// errorCode returns the first error code in Telnyx's error envelope.
func errorCode(raw []byte) string {
	var env struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Errors) == 0 {
		return ""
	}
	return env.Errors[0].Code
}

// errorMessage extracts the first detail from Telnyx's error envelope
// ({"errors":[{"code","title","detail"}]}), falling back to the raw body.
func errorMessage(raw []byte) string {
	var env struct {
		Errors []struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && len(env.Errors) > 0 {
		e := env.Errors[0]
		if e.Detail != "" {
			return e.Title + ": " + e.Detail
		}
		return e.Title
	}
	return strings.TrimSpace(string(raw))
}
