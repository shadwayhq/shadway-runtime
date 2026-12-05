package eventview

import (
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestEventViewReconstructsUnion proves the read path rebuilds the full
// discriminated union from a stored row: the base fields wrap the stored `data`
// blob, and the generated union decodes it by its type. This is the load-bearing
// part of the events read model — it must work for a variant it has never been
// told about by name, which is why Project switches on nothing.
func TestEventViewReconstructsUnion(t *testing.T) {
	occurred := time.Date(2026, 8, 13, 10, 30, 0, 0, time.UTC)
	stored := storage.Event{
		ID:        "evt_01K2GZ3A2B3C4D5E6F7GHJKMNP",
		Mode:      "live",
		MandateID: "mnd_01K2GY1A2B3C4D5E6F7GHJKMNP",
		Sequence:  42,
		Type:      "external_event.received",
		// The stored `data` is exactly the variant's data object.
		Data: []byte(`{"external_event":{"payload":{"message_id":"m_1"},` +
			`"received_at":"2026-08-13T10:29:00Z","type":"email.delivered"}}`),
		OccurredAt: occurred,
	}

	ev, err := Project(stored, stored.Mode)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}

	// The union resolves to the right variant by its discriminator.
	got, err := ev.Discriminator()
	if err != nil {
		t.Fatalf("Discriminator: %v", err)
	}
	if got != "external_event.received" {
		t.Errorf("discriminator = %q, want external_event.received", got)
	}

	// And decodes to that variant with base fields and data intact.
	variant, err := ev.AsExternalEventReceivedEvent()
	if err != nil {
		t.Fatalf("AsExternalEventReceivedEvent: %v", err)
	}
	if variant.Id != stored.ID || string(variant.Mandate) != stored.MandateID {
		t.Errorf("base fields = id %q mandate %q, want %q / %q", variant.Id, variant.Mandate, stored.ID, stored.MandateID)
	}
	if variant.Sequence != stored.Sequence || !variant.Livemode {
		t.Errorf("sequence=%d livemode=%v, want %d / true", variant.Sequence, variant.Livemode, stored.Sequence)
	}
	if !variant.OccurredAt.Equal(occurred) {
		t.Errorf("occurred_at = %v, want %v", variant.OccurredAt, occurred)
	}
	if variant.Data.ExternalEvent.Type != "email.delivered" {
		t.Errorf("data.external_event.type = %q, want email.delivered", variant.Data.ExternalEvent.Type)
	}
}

// TestEventViewProjectsExecutionCompleted locks the shape the execution producer
// emits: a completed execution carries its capability, status, timing, and a null
// error, and projects cleanly into the contract's union variant.
func TestEventViewProjectsExecutionCompleted(t *testing.T) {
	stored := storage.Event{
		ID:        "evt_01K2GZ3A2B3C4D5E6F7GHJKMNP",
		Mode:      "test",
		MandateID: "mnd_01K2GY1A2B3C4D5E6F7GHJKMNP",
		Sequence:  7,
		Type:      "capability.execution_completed",
		Data: []byte(`{"execution":{"id":"exec:mnd_1:0:0","capability":"email.send",` +
			`"status":"completed","started_at":"2026-08-19T12:00:00Z",` +
			`"completed_at":"2026-08-19T12:00:01Z","duration_ms":1000,"error":null}}`),
		OccurredAt: time.Date(2026, 8, 19, 12, 0, 1, 0, time.UTC),
	}

	ev, err := Project(stored, stored.Mode)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	got, err := ev.Discriminator()
	if err != nil {
		t.Fatalf("Discriminator: %v", err)
	}
	if got != "capability.execution_completed" {
		t.Errorf("discriminator = %q, want capability.execution_completed", got)
	}
	variant, err := ev.AsCapabilityExecutionCompletedEvent()
	if err != nil {
		t.Fatalf("AsCapabilityExecutionCompletedEvent: %v", err)
	}
	if variant.Data.Execution.Capability != "email.send" || string(variant.Data.Execution.Status) != "completed" {
		t.Errorf("execution = %+v, want email.send/completed", variant.Data.Execution)
	}
	if variant.Data.Execution.Error != nil {
		t.Errorf("completed execution carries error %+v, want nil", variant.Data.Execution.Error)
	}
}
