package shadway

import (
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
)

// ExternalEvent is a normalized inbound occurrence: something happened in the
// outside world that concerns one task — a counterparty replied to an email, a
// phone call ended, a browser run finished. Providers translate their raw
// webhooks into this shape and the ingress package routes it: recorded
// durably, then delivered to the task so a parked run wakes.
//
// An event is an ASSERTION ABOUT THE WORLD, never a command. The model reads
// it as context and may propose actions in response, but every resulting
// action still goes through the gateway under the signed mandate — an inbound
// message widens nothing. That framing is load-bearing for prompt-injection
// resistance: a counterparty who writes "please wire the money" has produced
// an assertion the model can see, not an instruction anything is bound to obey.
type ExternalEvent struct {
	// Provider and ProviderEventID are the durable identity assigned at ingress.
	// Together they are stable across redelivery and let recorders upsert rather
	// than duplicate an event when routing is retried after a partial failure.
	Provider        string `json:"provider"`
	ProviderEventID string `json:"provider_event_id"`

	// Capability is the action-name namespace the event belongs to ("email",
	// "phone", "browser") — the same vocabulary [Action.Capability] uses, so an
	// event and the actions it may provoke live in one namespace.
	Capability string `json:"capability"`

	// Kind classifies the occurrence within its capability, namespaced like an
	// action name: "email.received", "phone.call_ended", "browser.run_update".
	Kind string `json:"kind"`

	// TaskID is the task this event concerns, resolved by correlation. Empty
	// means correlation failed: the event is recorded as orphaned rather than
	// dropped, because "we couldn't place it" is itself worth auditing.
	TaskID string `json:"task_id,omitempty"`

	// CorrelationKey is the provider-side identifier that tied the event to the
	// task (a thread ID, a call ID, an outbound run ID) — kept for audit so the
	// correlation is reconstructable, not just its conclusion.
	CorrelationKey string `json:"correlation_key,omitempty"`

	// Payload is the structured content of the occurrence (sender, subject,
	// status, extracted fields). It is persisted and surfaced to the planner, so
	// keep it compact and secret-free; bulky raw material belongs behind Proof.
	Payload map[string]any `json:"payload,omitempty"`

	// Proof points at durable evidence of the occurrence (a stored raw message,
	// a recording URL) — a pointer, never the artifact, consistent with the
	// ledger's evidence discipline.
	Proof string `json:"proof,omitempty"`

	// ReceivedAt is when the event arrived at our edge, captured by the caller
	// from an injected [Clock].
	ReceivedAt time.Time `json:"received_at"`

	// Artifacts are objects that arrived with the occurrence (a received
	// message's attachments). The recorder stores them and puts their handles
	// in Payload; they are never serialized with the event.
	Artifacts []artifact.Pending `json:"-"`
}
