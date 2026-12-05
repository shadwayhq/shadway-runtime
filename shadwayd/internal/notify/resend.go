package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

const resendEndpoint = "https://api.resend.com/emails"

// ResendSender sends through Resend's HTTP API. It speaks the API directly, as
// admission email does, rather than taking a vendor SDK into the service.
type ResendSender struct {
	key      string
	from     string
	endpoint string
	client   *http.Client
}

var _ Sender = (*ResendSender)(nil)

// NewResendSender returns a sender, or nil when key or from is empty so the
// caller can treat email as unconfigured.
func NewResendSender(key, from string) *ResendSender {
	if key == "" || from == "" {
		return nil
	}
	return &ResendSender{
		key: key, from: from, endpoint: resendEndpoint,
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// SendError is a non-2xx answer from the provider.
type SendError struct {
	Status int
}

func (e *SendError) Error() string {
	return fmt.Sprintf("notify: email provider returned HTTP %d", e.Status)
}

// Permanent reports whether retrying the same request cannot help. 409 is an
// idempotent request still in flight and 429 is throttling; both clear.
func (e *SendError) Permanent() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusConflict && e.Status != http.StatusTooManyRequests
}

// Send posts one email.
func (s *ResendSender) Send(ctx context.Context, m Message) error {
	from := s.from
	if m.FromName != "" {
		from = withDisplayName(s.from, m.FromName)
	}
	var replyTo []string
	if m.ReplyTo != "" {
		replyTo = []string{m.ReplyTo}
	}
	payload, err := json.Marshal(struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		Text    string   `json:"text"`
		HTML    string   `json:"html"`
		ReplyTo []string `json:"reply_to,omitempty"`
	}{From: from, To: []string{m.To}, Subject: m.Subject, Text: m.Text, HTML: m.HTML, ReplyTo: replyTo})
	if err != nil {
		return fmt.Errorf("notify: encode email: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	if m.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", m.IdempotencyKey)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: send email: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &SendError{Status: res.StatusCode}
	}
	return nil
}

// withDisplayName puts name on from's address. The name is quoted and
// stripped of characters that could break the header.
func withDisplayName(from, name string) string {
	address := from
	if parsed, err := mail.ParseAddress(from); err == nil {
		address = parsed.Address
	}
	name = strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r == '<' || r == '>' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, name)
	return (&mail.Address{Name: name, Address: address}).String()
}
