package phonebind

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestDecideInbound proves an inbound call to an assigned number returns the
// pinned voice agent with the number and agent in metadata, while an unassigned
// or unknown number returns the empty (fail-closed) decision.
func TestDecideInbound(t *testing.T) {
	f := newConvergerFixture(t)
	ctx := context.Background()
	b := &Binding{store: f.store, voiceAgentID: "agent_default", voiceAgentVersion: 2}

	agentID := f.seedAgent(t)
	res, err := f.store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: f.orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	e164 := "+1302" + ids.New("n")[2:9]
	pn, err := f.store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{
		OrgID: f.orgID, Mode: "test", ResourceID: res.ID, E164: e164, AssignmentStatus: storage.PhoneAvailable,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: f.orgID, Mode: "test", From: storage.PhoneAvailable, To: storage.PhoneAssigned, AssignedAgentID: agentID,
	}); err != nil {
		t.Fatal(err)
	}

	// Assigned number: accept with the pinned agent and identifying metadata.
	got, err := b.DecideInbound(ctx, phone.InboundCall{ToNumber: e164})
	if err != nil {
		t.Fatal(err)
	}
	if got.OverrideAgentID != "agent_default" || got.OverrideAgentVersion != 2 {
		t.Fatalf("decision = %+v, want the pinned agent", got)
	}
	if got.Metadata["shadway_agent_id"] != agentID || got.Metadata["shadway_phone_number_id"] != pn.ID {
		t.Fatalf("decision metadata = %+v", got.Metadata)
	}

	// Unknown number: fail-closed empty decision.
	empty, err := b.DecideInbound(ctx, phone.InboundCall{ToNumber: "+13025559999"})
	if err != nil {
		t.Fatal(err)
	}
	if empty.OverrideAgentID != "" {
		t.Fatalf("unknown number should reject, got %+v", empty)
	}
}
