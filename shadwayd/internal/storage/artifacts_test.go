package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// seedArtifact inserts a ready blob and an artifact for it, so evidence rows
// have something to cite. It returns the artifact as stored.
func seedArtifact(t *testing.T, s *Store, orgID, mandateID string, createdAt time.Time) artifact.Artifact {
	t.Helper()
	ctx := context.Background()
	sha := "7c222fb2927d828af22f592134e8932480637c0d4c64d0a3fa8f0b1f7c8896f7"
	blob, err := s.UpsertBlob(ctx, Blob{
		ID: ids.New("blb"), OrgID: orgID, SHA256: sha, SizeBytes: 184220,
		ObjectKey: "orgs/" + orgID + "/blobs/sha256/" + sha, CreatedAt: createdAt,
	})
	if err != nil {
		t.Fatalf("seed blob: %v", err)
	}
	a := artifact.Artifact{
		ID: ids.New("art"), OrgID: orgID, Mode: "test", MandateID: mandateID,
		Kind: artifact.KindDocument, MediaType: "application/pdf", Filename: "Acme revised proposal.pdf",
		SizeBytes: 184220, SHA256: sha, BlobID: blob.ID,
		Source: artifact.Source{
			SourceInstanceID: "src_test", ExternalID: ids.New("ext"), URI: "email://message/msg_8472",
			RetrievedAt: createdAt, Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential},
		},
		State: artifact.StateReady, CreatedAt: createdAt,
	}
	if err := s.InsertArtifact(ctx, a, "op:seed"); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	stored, err := s.GetArtifact(ctx, a.ID, orgID, "test")
	if err != nil {
		t.Fatalf("read back artifact: %v", err)
	}
	return stored
}

// TestArtifactRepository proves the artifact rows round-trip their provenance
// and security, dedupe on identity, and that relations refuse to cross
// tenants.
func TestArtifactRepository(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, _, mandateID := seedSemanticMandate(t, store)
	base := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)

	a := seedArtifact(t, store, orgID, mandateID, base)
	if a.Source.Security.Classification != artifact.ClassificationConfidential || a.State != artifact.StateReady || a.BlobID == "" {
		t.Fatalf("stored artifact = %+v", a)
	}
	again, err := store.FindArtifactByIdentity(ctx, orgID, "test", mandateID, a.SHA256, a.Source)
	if err != nil || again.ID != a.ID {
		t.Fatalf("FindArtifactByIdentity = %+v, %v", again, err)
	}
	if _, err := store.GetArtifactInMandate(ctx, a.ID, orgID, "test", ids.New("mnd")); err != ErrNotFound {
		t.Fatalf("artifact visible from another mandate: %v", err)
	}

	b := seedArtifact(t, store, orgID, mandateID, base.Add(time.Second))
	rel := artifact.Relation{FromID: b.ID, ToID: a.ID, Kind: artifact.RelationAttachmentOf}
	if err := store.InsertRelation(ctx, orgID, "test", rel); err != nil {
		t.Fatalf("InsertRelation: %v", err)
	}
	if err := store.InsertRelation(ctx, ids.New("org"), "test", rel); err != ErrNotFound {
		t.Fatalf("cross-tenant relation: %v; want ErrNotFound", err)
	}
	rels, err := store.ListRelations(ctx, a.ID)
	if err != nil || len(rels) != 1 || rels[0] != rel {
		t.Fatalf("ListRelations = %+v, %v", rels, err)
	}

	page, err := store.ListMandateArtifacts(ctx, orgID, "test", mandateID, 10, nil, nil)
	if err != nil || len(page) != 2 || page[0].ID != b.ID {
		t.Fatalf("ListMandateArtifacts = %+v, %v; want newest first", page, err)
	}
}
