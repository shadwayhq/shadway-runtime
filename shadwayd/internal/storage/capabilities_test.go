package storage

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func newTestCapability(orgID string) NewCapability {
	return NewCapability{
		OrgID: orgID, Mode: "test", Name: "billing.refund", Description: "Refund a payment.",
		Risk: "financial", Effect: "irreversible", InputSchema: []byte(`{"type":"object"}`),
		OutputSchema: []byte(`{"type":"object"}`), Authorize: []byte(`{}`), Verify: "read_after_write",
		Idempotency: "keyed",
		SchemaHash:  "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
		Metadata:    []byte(`{}`),
	}
}

// TestCapabilityDescriptionEditCutsRevisionSchemaImmutable proves the capability
// revision rule: changing the description appends a revision that carries every
// immutable field (risk, effect, schemas, idempotency) forward unchanged, while
// a status-only edit cuts no revision. A schema-breaking change is not
// expressible here at all — by contract it is a new capability.
func TestCapabilityDescriptionEditCutsRevisionSchemaImmutable(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	created, err := s.CreateCapability(ctx, newTestCapability(orgID))
	if err != nil {
		t.Fatalf("create capability: %v", err)
	}
	if created.CurrentRevision != 1 || created.ExecutionMode != "unavailable" {
		t.Fatalf("create = rev %d mode %q, want rev 1 unavailable", created.CurrentRevision, created.ExecutionMode)
	}

	// A status-only edit is head-only: no new revision.
	disabled := "disabled"
	updated, err := s.UpdateCapability(ctx, created.ID, orgID, "test", CapabilityPatch{Status: &disabled})
	if err != nil {
		t.Fatalf("status-only update: %v", err)
	}
	if updated.CurrentRevision != 1 {
		t.Errorf("current_revision after status edit = %d, want 1", updated.CurrentRevision)
	}
	if updated.Status != "disabled" {
		t.Errorf("status = %q, want disabled", updated.Status)
	}

	// A description edit appends revision 2, carrying the immutable fields forward.
	newDesc := "Refund a captured customer payment in full."
	updated, err = s.UpdateCapability(ctx, created.ID, orgID, "test", CapabilityPatch{Description: &newDesc})
	if err != nil {
		t.Fatalf("description update: %v", err)
	}
	if updated.CurrentRevision != 2 {
		t.Errorf("current_revision after description edit = %d, want 2", updated.CurrentRevision)
	}
	if updated.Description != newDesc {
		t.Errorf("description = %q, want the new text", updated.Description)
	}
	if updated.Risk != "financial" || updated.Effect != "irreversible" || updated.Idempotency != "keyed" {
		t.Errorf("immutable fields drifted on revision: %+v", updated)
	}
	if updated.SchemaHash != created.SchemaHash {
		t.Errorf("schema_hash changed on a doc-only edit: %q -> %q", created.SchemaHash, updated.SchemaHash)
	}

	// Revision 1 still holds the original description.
	got := s.mustGetRevisionDescription(t, created.ID, 1)
	if got != "Refund a payment." {
		t.Errorf("revision 1 description = %q, want the original (immutable)", got)
	}
}

func TestGetCapabilityIsScopedToOrgAndMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	created, err := s.CreateCapability(ctx, newTestCapability(orgID))
	if err != nil {
		t.Fatalf("create capability: %v", err)
	}
	if _, err := s.GetCapability(ctx, created.ID, orgID, "live"); err != ErrNotFound {
		t.Errorf("get in wrong mode = %v, want ErrNotFound", err)
	}
	if _, err := s.GetCapability(ctx, created.ID, ids.New("org"), "test"); err != ErrNotFound {
		t.Errorf("get in wrong org = %v, want ErrNotFound", err)
	}
}

func (s *Store) mustGetRevisionDescription(t *testing.T, capabilityID string, revision int) string {
	t.Helper()
	var desc string
	if err := s.pool.QueryRow(context.Background(),
		`select description from capability_revisions where capability_id = $1 and revision = $2`,
		capabilityID, revision).Scan(&desc); err != nil {
		t.Fatalf("read capability revision %d: %v", revision, err)
	}
	return desc
}
