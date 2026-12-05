package storage

import (
	"context"
	"strings"
	"testing"
)

// builtInCap builds a minimal valid built-in capability contract for name.
func builtInCap(orgID, name, schemaHash string) NewCapability {
	return NewCapability{
		OrgID: orgID, Mode: "test", Name: name, Description: "send email",
		Risk: "none", Effect: "write", InputSchema: []byte(`{"type":"object"}`),
		OutputSchema: []byte(`{"type":"object"}`), Authorize: []byte(`{}`),
		Verify: "read_after_write", Idempotency: "keyed", SchemaHash: schemaHash,
	}
}

// TestUpsertBuiltInCapabilityIsIdempotent proves catalog activation is safe to
// re-run: a first upsert creates the built-in head and revision 1, an unchanged
// re-run cuts no new revision, and a changed contract appends revision 2.
func TestUpsertBuiltInCapabilityIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	name := "email.send"
	hashA := strings.Repeat("a", 64)

	first, err := s.UpsertBuiltInCapability(ctx, builtInCap(orgID, name, hashA))
	if err != nil {
		t.Fatal(err)
	}
	if !first.BuiltIn {
		t.Fatal("upserted capability should be marked built_in")
	}
	if first.CurrentRevision != 1 || first.ExecutionMode != "unavailable" {
		t.Fatalf("first upsert = rev %d mode %q, want rev 1 unavailable", first.CurrentRevision, first.ExecutionMode)
	}

	// Re-running an unchanged contract cuts no new revision.
	same, err := s.UpsertBuiltInCapability(ctx, builtInCap(orgID, name, hashA))
	if err != nil {
		t.Fatal(err)
	}
	if same.CurrentRevision != 1 {
		t.Fatalf("unchanged re-upsert = rev %d, want rev 1", same.CurrentRevision)
	}

	// A changed contract appends the next revision.
	changed, err := s.UpsertBuiltInCapability(ctx, builtInCap(orgID, name, strings.Repeat("b", 64)))
	if err != nil {
		t.Fatal(err)
	}
	if changed.CurrentRevision != 2 {
		t.Fatalf("changed re-upsert = rev %d, want rev 2", changed.CurrentRevision)
	}
}

// TestBuiltInCapabilityPinsConsequenceFloor proves the consequence metadata is
// part of the pinned contract: it round-trips through a revision, an unchanged
// re-upsert cuts no new revision, and a change to the consequence floor alone
// (no schema change) appends one — so a re-tagged action reaches new mandates
// without pretending nothing changed.
func TestBuiltInCapabilityPinsConsequenceFloor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	name := "wire.transfer"
	hash := strings.Repeat("c", 64)

	spec := builtInCap(orgID, name, hash)
	spec.Consequence = "high"
	spec.Impacts = []string{"credit", "legal_standing"}
	spec.MaterialAmountMinor = 50000

	first, err := s.UpsertBuiltInCapability(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if first.Consequence != "high" || first.MaterialAmountMinor != 50000 {
		t.Fatalf("consequence floor = %q/%d, want high/50000", first.Consequence, first.MaterialAmountMinor)
	}
	if len(first.Impacts) != 2 || first.Impacts[0] != "credit" {
		t.Fatalf("impacts = %v, want [credit legal_standing]", first.Impacts)
	}

	// The floor round-trips through the read the resolver uses to build a task's
	// tools, so the runtime sees the same policy that was stored.
	byName, err := s.GetCapabilityByName(ctx, name, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if byName.Consequence != "high" || byName.MaterialAmountMinor != 50000 || len(byName.Impacts) != 2 {
		t.Fatalf("read back floor = %q/%d/%v", byName.Consequence, byName.MaterialAmountMinor, byName.Impacts)
	}

	// Re-upserting the identical contract cuts no revision.
	same, err := s.UpsertBuiltInCapability(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if same.CurrentRevision != 1 {
		t.Fatalf("unchanged floor re-upsert = rev %d, want rev 1", same.CurrentRevision)
	}

	// Raising only the consequence floor — same schemas, same effect — is a
	// contract change that appends a revision.
	spec.Consequence = "critical"
	bumped, err := s.UpsertBuiltInCapability(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if bumped.CurrentRevision != 2 {
		t.Fatalf("consequence-only change = rev %d, want rev 2", bumped.CurrentRevision)
	}
	if bumped.Consequence != "critical" {
		t.Fatalf("bumped floor = %q, want critical", bumped.Consequence)
	}
}
