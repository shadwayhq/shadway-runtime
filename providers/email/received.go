package email

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// KindReceived is the event a reply to a Shadway-address email becomes. Its
// payload has the mailbox capability's reply shape, so the email layer reads
// a reply the same way whichever way its email left.
const KindReceived = "email.received"

// receivedEventType is Resend's webhook type for an email it received.
const receivedEventType = "email.received"

const (
	// receivedBodyLimit clips the text the event carries. The job sees this
	// much; the full message stays readable through [Provider.ReadReceived].
	receivedBodyLimit = 1024
	// maxReplyRefs bounds how much of a long References chain becomes
	// correlation keys.
	maxReplyRefs = 10
)

// Received is a received email's content, as a person reads it.
type Received struct {
	Text string
	HTML string
}

// ReadReceived reads an email Resend received, by the id the event carried.
func (p *Provider) ReadReceived(ctx context.Context, id string) (Received, error) {
	r, err := p.client.GetReceived(ctx, id)
	if err != nil {
		return Received{}, err
	}
	return Received{Text: r.Text, HTML: r.HTML}, nil
}

// translateReceived turns Resend's notice of a received email into a reply
// event. Only replies are routed: an email that answers nothing Shadway sent
// (no In-Reply-To or References) has no job to reach, and neither does one
// whose sender's domain says, through DMARC, that it didn't send it.
func (tr *translator) translateReceived(ctx context.Context, deliveryID string, ev resend.Event, now time.Time) (ingress.RawEvent, bool, error) {
	if tr.client == nil {
		return ingress.RawEvent{}, false, nil
	}
	if ev.ResendID == "" {
		return ingress.RawEvent{}, false, fmt.Errorf("email: %s event carries no email id", ev.Type)
	}
	r, err := tr.client.GetReceived(ctx, ev.ResendID)
	if err != nil {
		// Without the headers there is nothing to correlate on; let Resend
		// redeliver rather than drop the reply.
		return ingress.RawEvent{}, false, fmt.Errorf("email: read received email: %w: %w", err, provider.ErrIngressNotReady)
	}
	if r.Authentication != nil && strings.EqualFold(r.Authentication.DMARC, "fail") {
		return ingress.RawEvent{}, false, nil
	}
	refs := replyRefs(r.Headers)
	if len(refs) == 0 {
		return ingress.RawEvent{}, false, nil
	}
	keys := make([]string, 0, len(refs))
	for _, ref := range refs {
		keys = append(keys, "rfc822:"+ref)
	}
	text := r.Text
	if strings.TrimSpace(text) == "" {
		text = htmlText(r.HTML)
	}
	sentAt := now
	if t, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil {
		sentAt = t
	}
	return ingress.RawEvent{
		Provider:        providerName,
		ProviderEventID: deliveryID,
		Capability:      "email",
		Kind:            KindReceived,
		CorrelationKeys: keys,
		Payload: map[string]any{
			// Resend has no conversation id; the reply finds its email by
			// in_reply_to instead.
			"thread_id":      "",
			"message_id":     r.ID,
			"rfc_message_id": canonicalMessageID(r.MessageID),
			"in_reply_to":    refs,
			"from":           r.From,
			"to":             r.To,
			"subject":        r.Subject,
			"body_text":      clip(text, receivedBodyLimit),
			"sent_at":        sentAt.UTC().Format(time.RFC3339),
		},
		Proof:      "email://received/" + r.ID,
		ReceivedAt: now,
	}, true, nil
}

// replyRefs reads the Message-IDs a reply answers, nearest first: its
// In-Reply-To, then its References from newest to oldest. Header names are
// matched without regard to case, as mail servers write them either way.
func replyRefs(headers map[string]string) []string {
	var inReplyTo, references string
	for k, v := range headers {
		switch strings.ToLower(k) {
		case "in-reply-to":
			inReplyTo = v
		case "references":
			references = v
		}
	}
	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		id := canonicalMessageID(raw)
		if id == "" || seen[id] || len(out) >= maxReplyRefs {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, f := range strings.Fields(inReplyTo) {
		add(f)
	}
	refs := strings.Fields(references)
	for i := len(refs) - 1; i >= 0; i-- {
		add(refs[i])
	}
	return out
}

var (
	breakTags = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/tr|/li|/h[1-6])\b[^>]*>`)
	dropTags  = regexp.MustCompile(`(?is)<\s*(style|script|head)\b.*?<\s*/\s*(style|script|head)\s*>`)
	anyTag    = regexp.MustCompile(`(?s)<[^>]*>`)
	blankRuns = regexp.MustCompile(`\n{3,}`)
)

// htmlText is the readable text of an HTML-only email, for the clipped
// preview a job sees.
func htmlText(s string) string {
	s = dropTags.ReplaceAllString(s, "")
	s = breakTags.ReplaceAllString(s, "\n")
	s = html.UnescapeString(anyTag.ReplaceAllString(s, ""))
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(blankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// clip cuts s to at most limit bytes without splitting a character.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// receivedEvent is the reply event's contract.
var receivedEvent = provider.EventSpec{
	Kind:        KindReceived,
	Description: "Someone replied to an email sent from a Shadway or custom-domain address.",
	// "rfc822" is the Message-ID the reply answers, which the send path
	// registers when it learns the sent email's Message-ID.
	CorrelationKeys: []string{"rfc822"},
	Payload: []shadway.ParamSpec{
		{Key: "thread_id", Type: shadway.ParamString, Required: true, Description: "Always '': Resend has no conversation id."},
		{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "Resend's id for the received email."},
		{Key: "rfc_message_id", Type: shadway.ParamString, Description: "The reply's RFC 5322 Message-ID (brackets stripped)."},
		{Key: "in_reply_to", Type: shadway.ParamStringList, Required: true, Description: "Message-IDs the reply answers, nearest first."},
		{Key: "from", Type: shadway.ParamString, Required: true, Description: "Sender address."},
		{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipient addresses."},
		{Key: "subject", Type: shadway.ParamString, Required: true, Description: "Subject line."},
		{Key: "body_text", Type: shadway.ParamString, Required: true, MaxLen: receivedBodyLimit, Description: "Body text, clipped to 1KB."},
		{Key: "sent_at", Type: shadway.ParamString, Required: true, Description: "RFC 3339 time Resend received it."},
	},
}
