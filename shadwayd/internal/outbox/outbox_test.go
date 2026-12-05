package outbox_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

func validEvent() outbox.Event {
	return outbox.Event{
		OrgID:      "org_1",
		Mode:       "live",
		MandateID:  "mnd_1",
		Type:       outbox.TypeMandateCreated,
		Data:       json.RawMessage(`{"mandate":{}}`),
		OccurredAt: time.Unix(1, 0),
		DedupeKey:  "mandate.created:mnd_1",
	}
}

func TestValidateAcceptsWellFormedEvent(t *testing.T) {
	if err := validEvent().Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejectsMalformed(t *testing.T) {
	cases := map[string]func(*outbox.Event){
		"no org":       func(e *outbox.Event) { e.OrgID = "" },
		"no mode":      func(e *outbox.Event) { e.Mode = "" },
		"no mandate":   func(e *outbox.Event) { e.MandateID = "" },
		"unknown type": func(e *outbox.Event) { e.Type = "mandate.exploded" },
		"no dedupe":    func(e *outbox.Event) { e.DedupeKey = "" },
		"no time":      func(e *outbox.Event) { e.OccurredAt = time.Time{} },
		"no payload":   func(e *outbox.Event) { e.Data = nil },
		"bad json":     func(e *outbox.Event) { e.Data = json.RawMessage(`{not json`) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := validEvent()
			mutate(&e)
			if err := e.Validate(); err == nil {
				t.Errorf("%s should fail validation", name)
			}
		})
	}
}

func TestTypeValid(t *testing.T) {
	all := []outbox.Type{
		outbox.TypeMandateCreated, outbox.TypeMandateStatusChanged, outbox.TypeMandateAmended,
		outbox.TypeMandateApprovalRequested, outbox.TypeCapabilityExecutionStarted,
		outbox.TypeCapabilityExecutionCompleted, outbox.TypeCapabilityExecutionFailed,
		outbox.TypeApprovalResolved, outbox.TypeExternalEventReceived,
		outbox.TypeCommitmentCreated, outbox.TypeCommitmentUpdated, outbox.TypeEvidenceCreated,
	}
	for _, ty := range all {
		if !ty.Valid() {
			t.Errorf("%q should be valid", ty)
		}
	}
	if outbox.Type("nonsense").Valid() {
		t.Error("unknown type should be invalid")
	}
}
