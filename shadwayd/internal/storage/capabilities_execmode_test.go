package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestSetCapabilityExecutionMode proves the single explicit write that makes a
// bound action runnable: a fresh capability defaults to 'unavailable', activation
// flips it to 'available' by name, and an unknown name is ErrNotFound rather than
// a silent no-op.
func TestSetCapabilityExecutionMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedMandate(t, s)

	sendCap, err := s.CreateCapability(ctx, NewCapability{
		OrgID: orgID, Mode: "test", Name: "email.send", Description: "send email",
		Risk: "communications", Effect: "write", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`),
		Authorize: []byte(`{}`), Verify: "read_after_write", Idempotency: "none",
		SchemaHash: strings.Repeat("a", 64), Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sendCap.ExecutionMode != "unavailable" {
		t.Fatalf("fresh capability mode = %q, want unavailable", sendCap.ExecutionMode)
	}

	if err := s.SetCapabilityExecutionMode(ctx, orgID, "test", "email.send", "available"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCapability(ctx, sendCap.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutionMode != "available" {
		t.Fatalf("mode = %q, want available", got.ExecutionMode)
	}

	if err := s.SetCapabilityExecutionMode(ctx, orgID, "test", "email.reply", "available"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown capability = %v, want ErrNotFound", err)
	}
}
