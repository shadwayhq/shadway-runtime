// Package ingressinbox decouples acknowledging a provider webhook from routing
// it. The HTTP edge verifies a delivery, holds the translated event in the
// ingress_inbox table and answers 200 in one insert; a Drainer on the workers
// routes held events through the unchanged SDK ingress pipeline.
//
// The pipeline's guarantees carry over because the pipeline itself is
// unchanged: its dedupe claim still makes routing exactly-once per provider
// event, correlation and recording are the same calls, and a wake still uses
// the provider event identity as its idempotency key. What the inbox adds is
// only durability between the 200 and the route: the vendor stops retrying at
// the 200, so from then on a failed route is retried here, with backoff,
// until it succeeds.
package ingressinbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrNotPersistable means the event carries something that cannot be held as
// JSON (a pending artifact's lazily fetched content). It wraps
// ingresshttp.ErrNotHeld, so the edge routes such an event inline instead.
var ErrNotPersistable = fmt.Errorf("ingressinbox: event cannot be held in the inbox: %w", ingresshttp.ErrNotHeld)

// Inbox is the edge's side: it holds one verified event for routing.
type Inbox struct {
	store *storage.Store
}

var _ ingresshttp.Inbox = (*Inbox)(nil)

// NewInbox returns the edge-side inbox over store.
func NewInbox(store *storage.Store) *Inbox {
	return &Inbox{store: store}
}

// Accept holds ev for a worker to route. A copy of a delivery still waiting is
// absorbed; one already routed is absorbed by the pipeline's dedupe later.
func (i *Inbox) Accept(ctx context.Context, ev ingress.RawEvent) error {
	body, err := Encode(ev)
	if err != nil {
		return err
	}
	return i.store.EnqueueIngressEvent(ctx, ev.Provider, ev.ProviderEventID, body)
}

// heldEvent is ingress.RawEvent as the inbox stores it. The SDK type carries
// no JSON tags and may carry artifacts with lazy content, so the inbox owns
// its own stable shape.
type heldEvent struct {
	Provider        string         `json:"provider"`
	ProviderEventID string         `json:"provider_event_id"`
	Capability      string         `json:"capability"`
	Kind            string         `json:"kind"`
	CorrelationKeys []string       `json:"correlation_keys,omitempty"`
	Payload         map[string]any `json:"payload,omitempty"`
	Proof           string         `json:"proof,omitempty"`
	ReceivedAt      time.Time      `json:"received_at"`
}

// Encode renders ev as the inbox stores it, or ErrNotPersistable.
func Encode(ev ingress.RawEvent) ([]byte, error) {
	if len(ev.Artifacts) > 0 {
		return nil, ErrNotPersistable
	}
	body, err := json.Marshal(heldEvent{
		Provider: ev.Provider, ProviderEventID: ev.ProviderEventID,
		Capability: ev.Capability, Kind: ev.Kind, CorrelationKeys: ev.CorrelationKeys,
		Payload: ev.Payload, Proof: ev.Proof, ReceivedAt: ev.ReceivedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("ingressinbox: encode %s/%s: %w", ev.Provider, ev.ProviderEventID, err)
	}
	return body, nil
}

// Decode restores an event Encode rendered. Numbers decode as json.Number, so
// an integer payload value keeps its exact digits through the inbox.
func Decode(body []byte) (ingress.RawEvent, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var h heldEvent
	if err := dec.Decode(&h); err != nil {
		return ingress.RawEvent{}, fmt.Errorf("ingressinbox: decode held event: %w", err)
	}
	return ingress.RawEvent{
		Provider: h.Provider, ProviderEventID: h.ProviderEventID,
		Capability: h.Capability, Kind: h.Kind, CorrelationKeys: h.CorrelationKeys,
		Payload: h.Payload, Proof: h.Proof, ReceivedAt: h.ReceivedAt,
	}, nil
}
