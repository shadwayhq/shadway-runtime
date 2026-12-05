package email

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// providerName is the adapter identity recorded on every emitted event — the
// capability, per the provider standard, so the ingress dedupe namespace
// survives a vendor swap.
const providerName = "email"

// Inbound event kinds this provider emits — the terminal-ish delivery outcomes
// a parked task should learn about. Engagement (opened, clicked) and in-flight
// lifecycle (sent, delivery_delayed, queued, scheduled) are authentic but not
// routed: they would wake a task with nothing to decide.
const (
	KindDelivered  = "email.delivered"
	KindBounced    = "email.bounced"
	KindComplained = "email.complained"
	KindFailed     = "email.failed"
	KindSuppressed = "email.suppressed"
)

// maxWebhookBodyBytes bounds work before JSON parsing. The edge enforces its
// own HTTP limit too; this is defense in depth for direct Translator callers.
const maxWebhookBodyBytes = 1 << 20

// routedKinds maps Resend's event type onto the provider's emitted kind. A type
// absent from the map is authentic-but-unrouted (ok=false, nil error).
var routedKinds = map[string]string{
	"email.delivered":  KindDelivered,
	"email.bounced":    KindBounced,
	"email.complained": KindComplained,
	"email.failed":     KindFailed,
	"email.suppressed": KindSuppressed,
}

// webhookSecretTTL bounds how long a secret fetched from the source is reused
// before it is re-read. It absorbs a burst of deliveries without a store hit per
// event, while a rotation converges within the window.
const webhookSecretTTL = 60 * time.Second

// translator is the ingress half. It verifies the Svix signature before
// parsing, and emits the svix-id HEADER as ProviderEventID — the value Resend
// documents stable across redeliveries, which is what makes the router's dedupe
// correct.
//
// The signing secret is resolved at verification time: a static secret (dev/env
// override) wins; otherwise the source is read and its value cached for a short
// window. The cache is guarded because deliveries arrive concurrently.
type translator struct {
	secret string
	source SecretSource
	// client reads a received email's content; the webhook carries only its id.
	client *resend.Client

	mu       sync.Mutex
	cached   string
	cachedAt time.Time
}

var _ provider.Translator = (*translator)(nil)

// resolveSecret returns the signing secret to verify this delivery with. The
// static secret wins; otherwise the source is read, cached for webhookSecretTTL
// against the injected clock. An unconfigured translator (no secret, no source)
// and a source that has no secret yet both surface as errors, which the edge maps
// to a retryable "ingress not ready" response.
func (tr *translator) resolveSecret(ctx context.Context, now time.Time) (string, error) {
	if tr.secret != "" {
		return tr.secret, nil
	}
	if tr.source == nil {
		return "", fmt.Errorf("email: no webhook secret configured: %w", provider.ErrIngressNotReady)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.cached != "" && now.Sub(tr.cachedAt) < webhookSecretTTL {
		return tr.cached, nil
	}
	secret, err := tr.source.WebhookSecret(ctx)
	if err != nil {
		// The source (a sealed endpoint row) is unavailable or has no secret yet:
		// transient, not a permanent rejection — the endpoint converges on provision.
		return "", fmt.Errorf("email: resolve webhook secret: %w: %w", err, provider.ErrIngressNotReady)
	}
	if secret == "" {
		return "", fmt.Errorf("email: source has no webhook secret: %w", provider.ErrIngressNotReady)
	}
	tr.cached, tr.cachedAt = secret, now
	return secret, nil
}

// Translate turns one raw Resend webhook delivery into the SDK's RawEvent.
// ok=false with a nil error means "authentic but not routed" (an engagement or
// in-flight event): the edge acknowledges and drops. An error means the
// delivery could not be judged (bad signature, malformed body): the edge
// returns 4xx (permanent) or 5xx per its own policy.
func (tr *translator) Translate(ctx context.Context, hdr http.Header, body []byte, now time.Time) (ingress.RawEvent, bool, error) {
	if len(body) > maxWebhookBodyBytes {
		return ingress.RawEvent{}, false, fmt.Errorf("email: webhook body exceeds %d-byte limit", maxWebhookBodyBytes)
	}
	secret, err := tr.resolveSecret(ctx, now)
	if err != nil {
		return ingress.RawEvent{}, false, err
	}
	deliveryID := hdr.Get("svix-id")
	if deliveryID == "" {
		return ingress.RawEvent{}, false, errors.New("email: missing svix-id header")
	}
	if err := resend.VerifyWebhook(secret, deliveryID,
		hdr.Get("svix-timestamp"), hdr.Get("svix-signature"), body, now); err != nil {
		return ingress.RawEvent{}, false, err
	}

	ev, err := resend.ParseEvent(body)
	if err != nil {
		return ingress.RawEvent{}, false, err
	}
	if ev.Type == receivedEventType {
		return tr.translateReceived(ctx, deliveryID, ev, now)
	}
	kind, routed := routedKinds[ev.Type]
	if !routed {
		// Authentic but not an occurrence we route (engagement, in-flight
		// lifecycle): ok=false with a nil error tells the edge to ack and drop.
		return ingress.RawEvent{}, false, nil
	}
	if ev.ResendID == "" {
		// Without the Resend id there is nothing to correlate the event to a send.
		return ingress.RawEvent{}, false, fmt.Errorf("email: %s event carries no email id", ev.Type)
	}

	payload := map[string]any{
		"message_id":     ev.ResendID,
		"rfc_message_id": canonicalMessageID(ev.RFCMessageID),
		"to":             ev.To,
		"subject":        ev.Subject,
		"at":             ev.CreatedAt,
	}
	if ev.Reason != "" {
		payload["reason"] = ev.Reason
	}

	return ingress.RawEvent{
		Provider:        providerName,
		ProviderEventID: deliveryID,
		Capability:      "email",
		Kind:            kind,
		// The delivery event correlates to the send by Resend's message id, the
		// key the channel wrote as ("email", "message:<id>") on promotion.
		CorrelationKeys: []string{"message:" + ev.ResendID},
		Payload:         payload,
		Proof:           "email://message/" + ev.ResendID,
		ReceivedAt:      now,
	}, true, nil
}

// Events declares the inbound contract the ingress half emits — the data the
// conformance harness holds the translator to, and the control plane's
// webhook-event schema source.
var Events = []provider.EventSpec{
	deliveryEvent(KindDelivered, "A sent message was accepted by the recipient's mail server."),
	deliveryEvent(KindBounced, "A sent message was rejected by the recipient's mail server."),
	deliveryEvent(KindComplained, "A recipient marked a sent message as spam."),
	deliveryEvent(KindFailed, "Resend could not send the message."),
	deliveryEvent(KindSuppressed, "A message was withheld because the address is on the suppression list."),
	receivedEvent,
}

// deliveryEvent builds one delivery EventSpec; every kind shares the same
// payload contract, differing only in name and description.
func deliveryEvent(kind, description string) provider.EventSpec {
	return provider.EventSpec{
		Kind:        kind,
		Description: description,
		// "message" is Resend's own send id — the key that ties the event back to
		// the email_messages row for tenant-scoped ownership at the ingress edge.
		CorrelationKeys: []string{"message"},
		Payload: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "Resend's message id."},
			{Key: "rfc_message_id", Type: shadway.ParamString, Description: "RFC 5322 Message-ID (brackets stripped); '' when absent."},
			{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipient addresses."},
			{Key: "subject", Type: shadway.ParamString, Required: true, Description: "Subject line."},
			{Key: "at", Type: shadway.ParamString, Required: true, Description: "Event time as Resend reported it."},
			{Key: "reason", Type: shadway.ParamString, Description: "Failure or bounce reason, when the event carries one."},
		},
	}
}
