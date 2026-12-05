// Package outbox defines the public event stream's vocabulary and the shape of an
// event to append. The runtime cannot produce this stream — its ledger is a
// per-task audit chain and several public events have no ledger source — so the
// service owns a transactional outbox: every state change appends its event in the
// SAME database transaction that made the change, so an event is never emitted
// without its state and state never changes without its event.
//
// This package is deliberately storage-free: it names the event types and carries
// an [Event] as plain data. The append itself (sequence allocation under a row
// lock, idempotency on the source-change identity) lives in the storage layer,
// the one place that touches sqlc and pgx. A later phase adds the LISTEN/NOTIFY
// tailer the SSE endpoint and webhook worker read from.
package outbox

import (
	"encoding/json"
	"fmt"
	"time"
)

// Type is the closed set of public event types, matching the events table's check
// constraint and the contract's event union. Adding one is a contract change: the
// enum here, the table constraint, and the OpenAPI union move together.
type Type string

const (
	TypeMandateCreated               Type = "mandate.created"
	TypeMandateStatusChanged         Type = "mandate.status_changed"
	TypeMandateProgress              Type = "mandate.progress"
	TypeMandateAmended               Type = "mandate.amended"
	TypeMandateApprovalRequested     Type = "mandate.approval_requested"
	TypeCapabilityExecutionStarted   Type = "capability.execution_started"
	TypeCapabilityExecutionCompleted Type = "capability.execution_completed"
	TypeCapabilityExecutionFailed    Type = "capability.execution_failed"
	TypeApprovalResolved             Type = "approval.resolved"
	TypeExternalEventReceived        Type = "external_event.received"
	TypeTaskSignalReceived           Type = "task_signal.received"
	TypeCommitmentCreated            Type = "commitment.created"
	TypeCommitmentUpdated            Type = "commitment.updated"
	TypeEvidenceCreated              Type = "evidence.created"
	TypeOperationNeedRaised          Type = "operation.need_raised"
	TypeOperationNeedResolved        Type = "operation.need_resolved"
	TypeActionMade                   Type = "action.made"
	TypeActionUsed                   Type = "action.used"
	TypeEmailUpdated                 Type = "email.updated"
)

// Valid reports whether t is a known event type.
func (t Type) Valid() bool {
	switch t {
	case TypeMandateCreated, TypeMandateStatusChanged, TypeMandateProgress, TypeMandateAmended,
		TypeMandateApprovalRequested, TypeCapabilityExecutionStarted,
		TypeCapabilityExecutionCompleted, TypeCapabilityExecutionFailed,
		TypeApprovalResolved, TypeExternalEventReceived, TypeTaskSignalReceived,
		TypeCommitmentCreated, TypeCommitmentUpdated, TypeEvidenceCreated,
		TypeOperationNeedRaised, TypeOperationNeedResolved, TypeActionMade, TypeActionUsed,
		TypeEmailUpdated:
		return true
	}
	return false
}

// Event is one public event to append. Its id and per-mandate sequence are
// assigned by the store at append time; the producer supplies everything else,
// including the DedupeKey — the identity of the source change — which is what
// makes appending idempotent for an at-least-once producer.
type Event struct {
	OrgID     string
	Mode      string
	MandateID string
	Type      Type
	// Data is the event's public payload as JSON, already shaped to the contract
	// (for example {"mandate": {...}} for mandate.created). The outbox stores it
	// verbatim; the producer owns its shape.
	Data       json.RawMessage
	OccurredAt time.Time
	// DedupeKey is the stable identity of the source change this event reports —
	// a ledger operation id, an approval step, a status transition token. The same
	// source change always yields the same key, so a producer that fires twice
	// appends once. It is unique per mandate.
	DedupeKey string
}

// Validate rejects a malformed event before it reaches the database, where the
// failure would be an opaque constraint violation. It is the producer contract:
// every field the events table requires must be present, the type must be known,
// and the payload must be non-empty JSON (the column is jsonb NOT NULL).
func (e Event) Validate() error {
	switch {
	case e.OrgID == "":
		return fmt.Errorf("outbox: event has no org")
	case e.Mode == "":
		return fmt.Errorf("outbox: event has no mode")
	case e.MandateID == "":
		return fmt.Errorf("outbox: event has no mandate")
	case !e.Type.Valid():
		return fmt.Errorf("outbox: unknown event type %q", e.Type)
	case e.DedupeKey == "":
		return fmt.Errorf("outbox: event has no dedupe key")
	case e.OccurredAt.IsZero():
		return fmt.Errorf("outbox: event has no occurrence time")
	case len(e.Data) == 0:
		return fmt.Errorf("outbox: event has no payload")
	case !json.Valid(e.Data):
		return fmt.Errorf("outbox: event payload is not valid JSON")
	}
	return nil
}
