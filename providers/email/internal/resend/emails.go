package resend

import (
	"context"
	"net/http"
	"net/url"
)

// SendRequest is one outbound email in Resend's wire shape (snake_case — the
// raw REST format, not the Node SDK's camelCase). ReplyTo is sent only when
// non-empty; Resend accepts a single string here.
type SendRequest struct {
	From    string   `json:"from"`
	To      []string `json:"to"`
	CC      []string `json:"cc,omitempty"`
	BCC     []string `json:"bcc,omitempty"`
	ReplyTo string   `json:"reply_to,omitempty"`
	Subject string   `json:"subject"`
	// Exactly one of HTML/Text carries the body, chosen by the caller's html flag.
	HTML string `json:"html,omitempty"`
	Text string `json:"text,omitempty"`
	// Attachments carry their bytes base64-encoded, as Resend takes them.
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is one file a send carries.
type Attachment struct {
	Filename    string `json:"filename"`
	Content     string `json:"content"`
	ContentType string `json:"content_type,omitempty"`
}

// SendResult is Resend's send response. The POST returns ONLY the id — the RFC
// 5322 Message-ID is not in the send response and must be enriched via
// [Client.GetEmail].
type SendResult struct {
	ID string `json:"id"`
}

// Send posts one email, forwarding idempotencyKey as Resend's Idempotency-Key
// header (24-hour retention; a same-key, same-payload retry is deduped by
// Resend to one send). apiKey overrides the client's platform key when a task
// brings its own; empty uses the platform key.
func (c *Client) Send(ctx context.Context, apiKey, idempotencyKey string, req SendRequest) (SendResult, error) {
	headers := map[string]string{}
	if idempotencyKey != "" {
		headers["Idempotency-Key"] = idempotencyKey
	}
	var out SendResult
	if err := c.do(ctx, http.MethodPost, "/emails", apiKey, headers, req, &out); err != nil {
		return SendResult{}, err
	}
	return out, nil
}

// Email is the subset of Resend's retrieve-email response the provider reads:
// the delivery lifecycle event and the RFC 5322 Message-ID (returned under the
// message_id key, angle brackets included — the caller canonicalizes).
type Email struct {
	ID        string `json:"id"`
	MessageID string `json:"message_id"`
	LastEvent string `json:"last_event"`
}

// GetEmail retrieves a sent email's current state — the delivery disposition
// (LastEvent) and, once Resend records it, the RFC Message-ID for enrichment.
func (c *Client) GetEmail(ctx context.Context, apiKey, id string) (Email, error) {
	var out Email
	if err := c.do(ctx, http.MethodGet, "/emails/"+url.PathEscape(id), apiKey, nil, nil, &out); err != nil {
		return Email{}, err
	}
	return out, nil
}

// Received is an email Resend received at a domain with receiving on. The
// webhook carries only its id; the content is read here.
type Received struct {
	ID        string            `json:"id"`
	From      string            `json:"from"`
	To        []string          `json:"to"`
	Subject   string            `json:"subject"`
	HTML      string            `json:"html"`
	Text      string            `json:"text"`
	Headers   map[string]string `json:"headers"`
	MessageID string            `json:"message_id"`
	CreatedAt string            `json:"created_at"`
	// Authentication is the receiving server's SPF, DKIM and DMARC verdicts:
	// pass, fail, gray, processing_failed or unknown. Nil on older emails.
	Authentication *struct {
		SPF   string `json:"spf"`
		DKIM  string `json:"dkim"`
		DMARC string `json:"dmarc"`
	} `json:"authentication"`
}

// GetReceived reads one received email, its inline images embedded in the
// HTML as data URIs so it renders without the attachments API.
func (c *Client) GetReceived(ctx context.Context, id string) (Received, error) {
	var out Received
	if err := c.do(ctx, http.MethodGet, "/emails/receiving/"+url.PathEscape(id)+"?html_format=data_uri", "", nil, nil, &out); err != nil {
		return Received{}, err
	}
	return out, nil
}
