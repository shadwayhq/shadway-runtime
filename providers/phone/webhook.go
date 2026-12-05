package phone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// providerName is the adapter identity recorded on every emitted event — the
// capability, per the provider standard, so the ingress dedupe namespace
// survives a vendor swap.
const providerName = "phone"

// Inbound event kinds this provider emits from the call-event webhook. These are
// the asynchronous lifecycle events a parked task should learn about — distinct
// from the synchronous inbound-call decision hook, which is not a translator
// event because no call object exists yet when it fires.
const (
	KindCallStarted       = "phone.call_started"
	KindCallEnded         = "phone.call_ended"
	KindCallAnalyzed      = "phone.call_analyzed"
	KindTranscriptUpdated = "phone.transcript_updated"
)

// maxWebhookBodyBytes bounds work before JSON parsing. The edge enforces its own
// HTTP limit too; this is defense in depth for direct Translator callers. A call
// event carries the whole transcript twice with per-word timings, which for an
// hour-long call approaches 1 MiB, hence the headroom.
const maxWebhookBodyBytes = 4 << 20

// signatureHeader is the header Retell carries its webhook signature in.
const signatureHeader = "X-Retell-Signature"

// routedKinds maps Retell's event name onto the provider's emitted kind. A name
// absent from the map is authentic-but-unrouted (ok=false, nil error).
var routedKinds = map[string]string{
	"call_started":       KindCallStarted,
	"call_ended":         KindCallEnded,
	"call_analyzed":      KindCallAnalyzed,
	"transcript_updated": KindTranscriptUpdated,
}

// webhookSecretTTL bounds how long a secret fetched from the source is reused
// before it is re-read.
const webhookSecretTTL = 60 * time.Second

// translator is the ingress half. It verifies the Retell signature before
// parsing, and emits "<call_id>:<event>" as ProviderEventID — Retell carries no
// delivery id, so this derived pair is what makes the router's dedupe stable
// across redeliveries of the same event.
type translator struct {
	secret string
	source SecretSource
	// observer receives each verified event's call detail before it is routed;
	// nil when the app keeps no call record. Set once at wiring, before serving.
	observer CallObserver

	mu       sync.Mutex
	cached   string
	cachedAt time.Time
}

var _ provider.Translator = (*translator)(nil)

// resolveSecret returns the signing secret to verify this delivery with. The
// static secret (the API key by default) wins; otherwise the source is read and
// cached for a short window. An unconfigured translator surfaces as an error,
// which the edge maps to a retryable "ingress not ready" response.
func (tr *translator) resolveSecret(ctx context.Context, now time.Time) (string, error) {
	if tr.secret != "" {
		return tr.secret, nil
	}
	if tr.source == nil {
		return "", fmt.Errorf("phone: no webhook secret configured: %w", provider.ErrIngressNotReady)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.cached != "" && now.Sub(tr.cachedAt) < webhookSecretTTL {
		return tr.cached, nil
	}
	secret, err := tr.source.WebhookSecret(ctx)
	if err != nil {
		return "", fmt.Errorf("phone: resolve webhook secret: %w: %w", err, provider.ErrIngressNotReady)
	}
	if secret == "" {
		return "", fmt.Errorf("phone: source has no webhook secret: %w", provider.ErrIngressNotReady)
	}
	tr.cached, tr.cachedAt = secret, now
	return secret, nil
}

// Translate turns one raw Retell call-event delivery into the SDK's RawEvent.
// ok=false with a nil error means "authentic but not routed": the edge
// acknowledges and drops. An error means the delivery could not be judged (bad
// signature, malformed body): the edge returns 4xx or 5xx per its own policy.
func (tr *translator) Translate(ctx context.Context, hdr http.Header, body []byte, now time.Time) (ingress.RawEvent, bool, error) {
	if len(body) > maxWebhookBodyBytes {
		return ingress.RawEvent{}, false, fmt.Errorf("phone: webhook body exceeds %d-byte limit", maxWebhookBodyBytes)
	}
	secret, err := tr.resolveSecret(ctx, now)
	if err != nil {
		return ingress.RawEvent{}, false, err
	}
	if err := retell.VerifyWebhook(secret, hdr.Get(signatureHeader), body, now); err != nil {
		return ingress.RawEvent{}, false, err
	}

	ev, err := retell.ParseEvent(body)
	if err != nil {
		return ingress.RawEvent{}, false, err
	}
	kind, routed := routedKinds[ev.Event]
	if !routed {
		return ingress.RawEvent{}, false, nil
	}
	if ev.Call.CallID == "" {
		return ingress.RawEvent{}, false, fmt.Errorf("phone: %s event carries no call id", ev.Event)
	}
	if tr.observer != nil {
		// The record is written before the event routes, so a page that wakes on
		// the event reads a record at least as new. A failed write fails the
		// delivery as retryable: the vendor redelivers and the write is idempotent.
		call := ev.Call
		call.Transcript = ev.CallTranscript()
		if err := tr.observer.ObserveCall(ctx, callDetail(detailKinds[ev.Event], call)); err != nil {
			return ingress.RawEvent{}, false, fmt.Errorf("phone: record call %s: %w: %w", ev.Call.CallID, err, provider.ErrIngressNotReady)
		}
	}

	payload := map[string]any{
		"call_id":   ev.Call.CallID,
		"status":    normalizeStatus(ev.Call.CallStatus),
		"direction": callDirection(ev.Call.Direction),
		"from":      ev.Call.FromNumber,
		"to":        ev.Call.ToNumber,
	}
	if summary := ev.Call.CallAnalysis.CallSummary; summary != "" {
		payload["summary"] = summary
	}
	if ev.Call.StartTimestamp != nil {
		payload["start_timestamp"] = *ev.Call.StartTimestamp
	}
	if ev.Call.EndTimestamp != nil {
		payload["end_timestamp"] = *ev.Call.EndTimestamp
	}
	if ev.Call.DurationMs != nil {
		payload["duration_ms"] = *ev.Call.DurationMs
	}

	return ingress.RawEvent{
		Provider:        providerName,
		ProviderEventID: providerEventID(ev.Event, ev.Call.CallID, body),
		Capability:      "phone",
		Kind:            kind,
		// The call correlates by its own id (the key the channel recorded), by the
		// operation id echoed in metadata (which lets a webhook that beats the
		// create response persist the id), and by the number it concerns.
		CorrelationKeys: correlationKeys(ev.Event, ev.Call),
		Payload:         payload,
		Proof:           "phone://call/" + ev.Call.CallID,
		ReceivedAt:      now,
	}, true, nil
}

// providerEventID derives the stable dedupe id for one delivery. Singleton
// lifecycle events (call_started, call_ended, call_analyzed) happen once per call,
// so the call id and event name identify them. transcript_updated repeats through
// a call, so it also folds in a hash of the body: a redelivery of the same update
// dedupes, while a genuinely new update is a distinct event the driver records.
func providerEventID(event, callID string, body []byte) string {
	if event != "transcript_updated" {
		return callID + ":" + event
	}
	sum := sha256.Sum256(body)
	return callID + ":transcript_updated:" + hex.EncodeToString(sum[:8])
}

// correlationKeys names the identifiers this event can be resolved by, in
// decreasing specificity: the call id, then the operation id (from metadata),
// then the number the event concerns.
func correlationKeys(event string, call retell.EventCall) []string {
	keys := []string{"call:" + call.CallID}
	if opID := call.Metadata[metadataOperationID]; opID != "" {
		keys = append(keys, "operation:"+opID)
	}
	if number := ourNumber(call); number != "" {
		keys = append(keys, "number:"+number)
	}
	// An inbound call's analysis is the one event that tells a job someone
	// called back; the app resolves the key to the caller's job from its own
	// record of the call, never from anything the caller sent.
	if event == "call_analyzed" && callDirection(call.Direction) == "inbound" {
		keys = append(keys, "callback:"+call.CallID)
	}
	return keys
}

// ourNumber returns the Shadway-owned number the event concerns: the from-number
// for an outbound call, the to-number for an inbound one.
func ourNumber(call retell.EventCall) string {
	if callDirection(call.Direction) == "inbound" {
		return call.ToNumber
	}
	return call.FromNumber
}

// callDirection normalizes Retell's direction, defaulting to outbound.
func callDirection(direction string) string {
	if direction == "inbound" {
		return "inbound"
	}
	return "outbound"
}

// Events declares the inbound contract the ingress half emits — the data the
// conformance harness holds the translator to, and the control plane's
// webhook-event schema source.
var Events = []provider.EventSpec{
	callEvent(KindCallStarted, "A call this task placed connected."),
	callEvent(KindCallEnded, "A call ended."),
	callEvent(KindCallAnalyzed, "A call's post-call analysis is ready. For a call someone made to the workspace, it reaches the job the caller belongs to."),
	callEvent(KindTranscriptUpdated, "A call's transcript advanced (a liveness signal, no transcript content)."),
}

// callEvent builds one call EventSpec; every kind shares the same compact
// payload contract, differing only in name and description. Transcripts and
// recordings are never in the payload — they live behind the Proof pointer.
func callEvent(kind, description string) provider.EventSpec {
	return provider.EventSpec{
		Kind:            kind,
		Description:     description,
		CorrelationKeys: []string{"call", "operation", "number", "callback"},
		Payload: []shadway.ParamSpec{
			{Key: "call_id", Type: shadway.ParamString, Required: true, Description: "The vendor's call id."},
			{Key: "status", Type: shadway.ParamString, Required: true, Description: "Normalized transport status."},
			{Key: "direction", Type: shadway.ParamString, Required: true, Description: "outbound or inbound."},
			{Key: "from", Type: shadway.ParamString, Description: "Caller number."},
			{Key: "to", Type: shadway.ParamString, Description: "Callee number."},
			{Key: "summary", Type: shadway.ParamString, Description: "Post-call summary, when analysis is ready."},
			{Key: "start_timestamp", Type: shadway.ParamNumber, Description: "Connected call start, Unix milliseconds."},
			{Key: "end_timestamp", Type: shadway.ParamNumber, Description: "Connected call end, Unix milliseconds."},
			{Key: "duration_ms", Type: shadway.ParamNumber, Description: "Final connected duration in milliseconds."},
		},
	}
}
