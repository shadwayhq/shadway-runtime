package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func graphRevision(orgID, mode, name, hash string) NewGraphRevision {
	return NewGraphRevision{
		OrgID: orgID, Mode: mode, Name: name, ExecutionMode: "available",
		Description: "File each purchase order.", Risk: "custom", Effect: "write",
		InputSchema: []byte(`{"type":"object"}`), OutputSchema: []byte(`{"type":"object"}`),
		Authorize: []byte(`{"safety":{"effect":"write"}}`), Verify: "read_after_write", Idempotency: "reconcilable",
		SchemaHash: hashA, Kind: "automation", Graph: []byte(`{"nodes":[],"edges":[]}`), GraphHash: hash,
	}
}

func eventsFor(typ string) func(PublishedRevision) []WorkspaceEventInput {
	return func(p PublishedRevision) []WorkspaceEventInput {
		return []WorkspaceEventInput{{
			Type: typ, SubjectType: SubjectCapability, SubjectID: p.Capability.ID,
			Data: []byte(`{}`), DedupeKey: typ + ":" + p.Revision.ID, OccurredAt: time.Now(),
		}}
	}
}

// TestPublishGraphRevisionLifecycle walks a recipe capability from its first
// publish through an append, an unchanged republish, and the fences that stop
// a stale or kind-changing publish.
func TestPublishGraphRevisionLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	first := graphRevision(orgID, "test", "purchasing.file_orders", hashA)
	first.Events = eventsFor("capability.published")
	pub, err := s.PublishGraphRevision(ctx, first)
	if err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if !pub.Created || pub.Revision.Revision != 1 || pub.Capability.CurrentRevision != 1 {
		t.Fatalf("first publish = %+v", pub)
	}
	if pub.Capability.Kind != "automation" || pub.Capability.GraphHash != hashA || pub.Capability.ExecutionMode != "available" {
		t.Errorf("head after first publish = kind %q hash %q mode %q", pub.Capability.Kind, pub.Capability.GraphHash, pub.Capability.ExecutionMode)
	}
	capID := pub.Capability.ID

	// The same name again as a first publish is refused.
	if _, err := s.PublishGraphRevision(ctx, graphRevision(orgID, "test", "purchasing.file_orders", hashB)); !errors.Is(err, ErrCapabilityNameTaken) {
		t.Fatalf("duplicate first publish err = %v, want ErrCapabilityNameTaken", err)
	}

	// An unchanged graph cuts nothing and emits nothing.
	same := graphRevision(orgID, "test", "", hashA)
	same.CapabilityID, same.ExpectedRevision = capID, 1
	same.Events = eventsFor("capability.published")
	again, err := s.PublishGraphRevision(ctx, same)
	if err != nil {
		t.Fatalf("unchanged publish: %v", err)
	}
	if again.Created || again.Revision.Revision != 1 {
		t.Fatalf("unchanged publish = created %v rev %d, want the current revision", again.Created, again.Revision.Revision)
	}

	next := graphRevision(orgID, "test", "", hashB)
	next.CapabilityID, next.ExpectedRevision = capID, 1
	next.Events = eventsFor("capability.published")
	second, err := s.PublishGraphRevision(ctx, next)
	if err != nil {
		t.Fatalf("second publish: %v", err)
	}
	if !second.Created || second.Revision.Revision != 2 || second.Capability.CurrentRevision != 2 {
		t.Fatalf("second publish = %+v", second)
	}

	// Revision 1 is untouched: the graph a mandate pinned never changes.
	r1, err := s.GetCapabilityRevision(ctx, capID, orgID, "test", 1)
	if err != nil {
		t.Fatalf("get revision 1: %v", err)
	}
	if r1.GraphHash != hashA {
		t.Errorf("revision 1 hash = %q, want %q", r1.GraphHash, hashA)
	}

	// A publish based on revision 1 is now stale.
	stale := graphRevision(orgID, "test", "", "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	stale.CapabilityID, stale.ExpectedRevision = capID, 1
	if _, err := s.PublishGraphRevision(ctx, stale); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale publish err = %v, want ErrRevisionConflict", err)
	}

	// An automation stays an automation.
	kind := graphRevision(orgID, "test", "", "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd")
	kind.CapabilityID, kind.ExpectedRevision, kind.Kind = capID, 2, "action"
	if _, err := s.PublishGraphRevision(ctx, kind); !errors.Is(err, ErrKindMismatch) {
		t.Fatalf("kind change err = %v, want ErrKindMismatch", err)
	}

	revs, err := s.ListCapabilityRevisions(ctx, capID, orgID, "test", 10, nil)
	if err != nil || len(revs) != 2 || revs[0].Revision != 2 {
		t.Fatalf("list revisions = %+v, %v", revs, err)
	}
	after := int32(2)
	older, err := s.ListCapabilityRevisions(ctx, capID, orgID, "test", 10, &after)
	if err != nil || len(older) != 1 || older[0].Revision != 1 {
		t.Fatalf("list revisions after 2 = %+v, %v", older, err)
	}

	// Exactly two publish events: the first and the second revision.
	evs, err := s.ListWorkspaceEvents(ctx, orgID, "test", WorkspaceEventFilter{SubjectID: capID}, 10, 0)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2", len(evs))
	}

	// Archive, idempotently, and then nothing publishes onto it.
	archived, err := s.ArchiveCapability(ctx, capID, orgID, "test", nil)
	if err != nil || archived.Status != "archived" || archived.ArchivedAt == nil {
		t.Fatalf("archive = %+v, %v", archived, err)
	}
	firstArchive := *archived.ArchivedAt
	again2, err := s.ArchiveCapability(ctx, capID, orgID, "test", nil)
	if err != nil || !again2.ArchivedAt.Equal(firstArchive) {
		t.Fatalf("re-archive = %+v, %v", again2, err)
	}
	after2 := graphRevision(orgID, "test", "", hashA)
	after2.CapabilityID, after2.ExpectedRevision = capID, 2
	if _, err := s.PublishGraphRevision(ctx, after2); !errors.Is(err, ErrCapabilityArchived) {
		t.Fatalf("publish onto archived err = %v, want ErrCapabilityArchived", err)
	}
	active := "active"
	if _, err := s.UpdateCapability(ctx, capID, orgID, "test", CapabilityPatch{Status: &active}); !errors.Is(err, ErrCapabilityArchived) {
		t.Fatalf("reactivate archived err = %v, want ErrCapabilityArchived", err)
	}
}

func TestUpdateCapabilityRefusesDirectArchive(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	c, err := s.CreateCapability(ctx, newTestCapability(orgID))
	if err != nil {
		t.Fatal(err)
	}
	archived := "archived"
	if _, err := s.UpdateCapability(ctx, c.ID, orgID, "test", CapabilityPatch{Status: &archived}); !errors.Is(err, ErrArchiveByCommand) {
		t.Fatalf("direct archive err = %v, want ErrArchiveByCommand", err)
	}
}

// TestRecipeRevisionsAreScopedToOrgAndMode proves a revision or draft of one
// workspace (or mode) is invisible from another.
func TestRecipeRevisionsAreScopedToOrgAndMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgA, orgB := seedOrg(t, s), seedOrg(t, s)
	pub, err := s.PublishGraphRevision(ctx, graphRevision(orgA, "test", "ops.sync", hashA))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, org, mode string
	}{
		{"other org", orgB, "test"},
		{"other mode", orgA, "live"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.GetCapabilityRevision(ctx, pub.Capability.ID, tc.org, tc.mode, 1); !errors.Is(err, ErrNotFound) {
				t.Errorf("get revision err = %v, want ErrNotFound", err)
			}
			if _, err := s.GetCapabilityRevisionByID(ctx, pub.Revision.ID, tc.org, tc.mode); !errors.Is(err, ErrNotFound) {
				t.Errorf("get revision by id err = %v, want ErrNotFound", err)
			}
			if _, err := s.ArchiveCapability(ctx, pub.Capability.ID, tc.org, tc.mode, nil); !errors.Is(err, ErrNotFound) {
				t.Errorf("archive err = %v, want ErrNotFound", err)
			}
		})
	}
	// The same name is free in the other mode.
	if _, err := s.PublishGraphRevision(ctx, graphRevision(orgA, "live", "ops.sync", hashA)); err != nil {
		t.Fatalf("same name in live: %v", err)
	}
}

// TestCapabilityUsages proves the used-by list names open mandates pinning any
// revision and other recipes whose agent steps name the capability, and drops
// a mandate once it ends.
func TestCapabilityUsages(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandateFor(t, s)
	target, err := s.PublishGraphRevision(ctx, graphRevision(orgID, "test", "billing.refund_recipe", hashA))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update mandates set capability_revision_ids = array[$1] where id = $2`, target.Revision.ID, mandateID); err != nil {
		t.Fatalf("pin revision: %v", err)
	}
	caller := graphRevision(orgID, "test", "ops.caller", hashB)
	caller.Graph = []byte(`{"nodes":[{"id":"a","type":"agent","agent":{"objective":"\"x\"","capabilities":["billing.refund_recipe"]}}],"edges":[]}`)
	callerPub, err := s.PublishGraphRevision(ctx, caller)
	if err != nil {
		t.Fatal(err)
	}
	usages, err := s.ListCapabilityUsages(ctx, target.Capability.ID, "billing.refund_recipe", orgID, "test", 10, nil, nil)
	if err != nil {
		t.Fatalf("usages: %v", err)
	}
	var got []string
	for _, u := range usages {
		got = append(got, u.Kind+":"+u.ID)
	}
	want := []string{"capability:" + callerPub.Capability.ID, "mandate:" + mandateID}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("usages = %v, want %v", got, want)
	}
	kind, id := usages[0].Kind, usages[0].ID
	page2, err := s.ListCapabilityUsages(ctx, target.Capability.ID, "billing.refund_recipe", orgID, "test", 10, &kind, &id)
	if err != nil || len(page2) != 1 || page2[0].ID != mandateID {
		t.Fatalf("usages page 2 = %+v, %v", page2, err)
	}
	if _, err := s.pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, mandateID); err != nil {
		t.Fatal(err)
	}
	usages, err = s.ListCapabilityUsages(ctx, target.Capability.ID, "billing.refund_recipe", orgID, "test", 10, nil, nil)
	if err != nil || len(usages) != 1 || usages[0].Kind != "capability" {
		t.Fatalf("usages after completion = %+v, %v", usages, err)
	}
}
