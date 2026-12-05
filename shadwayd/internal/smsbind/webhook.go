package smsbind

// Telnyx signs v2 messaging webhooks with the account's Ed25519 key over the
// literal "{telnyx-timestamp}|{raw body}". The edge must verify the exact bytes
// it received, before any parsing, since re-serializing would change them.

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/sms"
)

// WebhookTolerance bounds how far a delivery's timestamp may drift from now
// before it is rejected as a possible replay. Telnyx's guidance is 5 minutes.
const WebhookTolerance = 5 * time.Minute

const (
	signatureHeader = "telnyx-signature-ed25519"
	timestampHeader = "telnyx-timestamp"
)

// Verification failure modes. Every one is permanent: no redelivery of the
// same bytes can pass, so the edge answers 4xx and the vendor stops.
var (
	ErrNoSignature   = errors.New("sms: missing webhook signature")
	ErrStaleDelivery = errors.New("sms: webhook timestamp outside tolerance (possible replay)")
	ErrNoMatch       = errors.New("sms: webhook signature did not match")
)

// WebhookKind classifies a verified delivery.
type WebhookKind int

const (
	// WebhookIgnored is authentic but carries nothing the runtime acts on
	// (message.sent, a replay test). The edge acknowledges and drops it.
	WebhookIgnored WebhookKind = iota + 1
	// WebhookInbound is a message.received: a person texted a number.
	WebhookInbound
	// WebhookDelivery is a message.finalized for an outbound message.
	WebhookDelivery
)

// Webhook is one verified, parsed Telnyx messaging delivery.
type Webhook struct {
	// EventID is the envelope id, stable across Telnyx's redeliveries.
	EventID  string
	Kind     WebhookKind
	Inbound  sms.InboundMessage
	Delivery sms.DeliveryUpdate
}

// Verifier checks Telnyx webhook signatures against the account public key.
type Verifier struct {
	key ed25519.PublicKey
}

// NewVerifier decodes the base64 public key shown in the Telnyx portal.
func NewVerifier(publicKey string) (*Verifier, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKey))
	if err != nil {
		return nil, fmt.Errorf("smsbind: decode telnyx public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("smsbind: telnyx public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return &Verifier{key: ed25519.PublicKey(raw)}, nil
}

// Verify returns nil iff the delivery carries a valid signature over its raw
// body and a timestamp within tolerance of now.
func (v *Verifier) Verify(hdr http.Header, body []byte, now time.Time) error {
	sig, ts := hdr.Get(signatureHeader), hdr.Get(timestampHeader)
	if sig == "" || ts == "" {
		return ErrNoSignature
	}
	seconds, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrNoMatch
	}
	if delta := now.Sub(time.Unix(seconds, 0)); delta > WebhookTolerance || delta < -WebhookTolerance {
		return ErrStaleDelivery
	}
	decoded, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		return ErrNoMatch
	}
	if !ed25519.Verify(v.key, signedContent(ts, body), decoded) {
		return ErrNoMatch
	}
	return nil
}

// SignWebhook signs one delivery the way Telnyx does. Tests and local drills
// use it so they exercise the real verifier rather than a stub.
func SignWebhook(key ed25519.PrivateKey, body []byte, now time.Time) http.Header {
	ts := strconv.FormatInt(now.Unix(), 10)
	hdr := http.Header{}
	hdr.Set(timestampHeader, ts)
	hdr.Set(signatureHeader, base64.StdEncoding.EncodeToString(ed25519.Sign(key, signedContent(ts, body))))
	return hdr
}

func signedContent(ts string, body []byte) []byte {
	out := make([]byte, 0, len(ts)+1+len(body))
	out = append(out, ts...)
	out = append(out, '|')
	return append(out, body...)
}

// webhookEnvelope is the subset of Telnyx's v2 event envelope the runtime
// reads. Unknown fields are ignored so additive vendor changes do not break
// ingestion.
type webhookEnvelope struct {
	Data struct {
		ID         string        `json:"id"`
		EventType  string        `json:"event_type"`
		OccurredAt time.Time     `json:"occurred_at"`
		Payload    messageRecord `json:"payload"`
	} `json:"data"`
}

// messageRecord is Telnyx's message object as webhooks and GET
// /v2/messages/{id} both return it.
type messageRecord struct {
	ID        string `json:"id"`
	Direction string `json:"direction"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Parts     int64  `json:"parts"`
	From      struct {
		PhoneNumber string `json:"phone_number"`
	} `json:"from"`
	To []struct {
		PhoneNumber string `json:"phone_number"`
		Status      string `json:"status"`
	} `json:"to"`
	CC []struct {
		PhoneNumber string `json:"phone_number"`
	} `json:"cc"`
	Media []struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
		Size        int64  `json:"size"`
		HashSHA256  string `json:"hash_sha256"`
	} `json:"media"`
	// AutoresponseType names the consent keyword Telnyx already
	// answered. It is documented for opt-out but absent from the
	// payload schema, so the body is classified as a fallback.
	AutoresponseType string    `json:"autoresponse_type"`
	ReceivedAt       time.Time `json:"received_at"`
}

// ParseWebhook decodes a verified delivery. Call it only after Verify.
func ParseWebhook(body []byte) (Webhook, error) {
	var env webhookEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Webhook{}, fmt.Errorf("smsbind: decode webhook: %w", err)
	}
	d := env.Data
	if d.ID == "" {
		return Webhook{}, errors.New("smsbind: webhook has no event id")
	}
	p := d.Payload
	switch d.EventType {
	case "message.received":
		msg, err := p.inbound(d.OccurredAt)
		if err != nil {
			return Webhook{}, err
		}
		return Webhook{EventID: d.ID, Kind: WebhookInbound, Inbound: msg}, nil
	case "message.finalized":
		if p.ID == "" || len(p.To) == 0 {
			return Webhook{}, errors.New("smsbind: delivery update is missing id or to")
		}
		return Webhook{EventID: d.ID, Kind: WebhookDelivery, Delivery: sms.DeliveryUpdate{
			ID: p.ID, To: p.To[0].PhoneNumber, Status: p.To[0].Status, OccurredAt: d.OccurredAt,
		}}, nil
	default:
		return Webhook{EventID: d.ID, Kind: WebhookIgnored}, nil
	}
}

// inbound converts a received message record. fallback stands in for a
// missing received_at.
func (p messageRecord) inbound(fallback time.Time) (sms.InboundMessage, error) {
	if p.ID == "" || p.From.PhoneNumber == "" || len(p.To) == 0 || p.To[0].PhoneNumber == "" {
		return sms.InboundMessage{}, errors.New("smsbind: inbound message is missing id, from, or to")
	}
	msg := sms.InboundMessage{
		ID: p.ID, From: p.From.PhoneNumber, To: p.To[0].PhoneNumber, Type: p.Type,
		Body: p.Text, Parts: p.Parts, ReceivedAt: p.ReceivedAt,
		Keyword: keywordFor(p.AutoresponseType, p.Text),
	}
	if msg.ReceivedAt.IsZero() {
		msg.ReceivedAt = fallback
	}
	for _, cc := range p.CC {
		msg.CC = append(msg.CC, cc.PhoneNumber)
	}
	// A group MMS lists every participant in to; the workspace number is
	// the first, and the rest are other people on the thread.
	for _, to := range p.To[1:] {
		msg.CC = append(msg.CC, to.PhoneNumber)
	}
	for _, m := range p.Media {
		msg.Media = append(msg.Media, sms.Media{URL: m.URL, ContentType: m.ContentType, Size: m.Size, SHA256: m.HashSHA256})
	}
	return msg, nil
}

// keywordFor prefers Telnyx's own classification, since Telnyx is what
// actually blocked or unblocked the sender, and falls back to the body.
func keywordFor(autoresponse, body string) sms.Keyword {
	switch strings.ToUpper(autoresponse) {
	case "STOP":
		return sms.KeywordStop
	case "START":
		return sms.KeywordStart
	case "HELP":
		return sms.KeywordHelp
	}
	return sms.ClassifyKeyword(body)
}
