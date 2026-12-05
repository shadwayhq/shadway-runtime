package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// seedSemanticMandate creates the tenant scaffolding the semantic-layer rows
// hang off: an organization, an actor, an agent, and one mandate in test mode.
func seedSemanticMandate(t *testing.T, s *Store) (orgID, actorID, mandateID string) {
	t.Helper()
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)
	mandateID = ids.New("mnd")
	if _, err := s.pool.Exec(ctx,
		`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		 values ($1,$2,'test',$3,$4,'do a thing','working',$5)`,
		mandateID, orgID, agentID, agentRevID, actorID); err != nil {
		t.Fatalf("seed mandate: %v", err)
	}
	return orgID, actorID, mandateID
}

func commitmentFixture(orgID, actorID, mandateID, status, resolution string, createdAt time.Time) NewCommitment {
	return NewCommitment{
		ID: ids.New("cmt"), OrgID: orgID, Mode: "test", MandateID: mandateID,
		Direction: "received", Description: "supplier will send a revised quote",
		Status: status, Resolution: resolution,
		CreatedBy: actorID, CreatedAt: createdAt, UpdatedAt: createdAt,
	}
}

// TestCommitmentStatusProjection proves the read model maps the runtime's
// Phase 8 lifecycle onto the contract's five-state enum: pre-binding stages
// read as active, discharged splits on its resolution, and terminal states
// pass through. The public API must never see an internal status.
func TestCommitmentStatusProjection(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, actorID, mandateID := seedSemanticMandate(t, store)

	cases := []struct {
		name       string
		status     string
		resolution string
		wantPublic string
	}{
		{name: "offered reads active", status: "offered", wantPublic: "active"},
		{name: "conditional reads active", status: "conditional", wantPublic: "active"},
		{name: "active passes through", status: "active", wantPublic: "active"},
		{name: "discharged fulfilled", status: "discharged", resolution: "fulfilled", wantPublic: "fulfilled"},
		{name: "discharged released", status: "discharged", resolution: "released", wantPublic: "released"},
		{name: "breached passes through", status: "breached", wantPublic: "breached"},
		{name: "canceled passes through", status: "canceled", wantPublic: "canceled"},
	}
	base := time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := commitmentFixture(orgID, actorID, mandateID, tc.status, tc.resolution, base.Add(time.Duration(i)*time.Second))
			if err := store.CreateCommitment(ctx, c); err != nil {
				t.Fatalf("CreateCommitment: %v", err)
			}
			got, err := store.GetCommitment(ctx, c.ID, orgID, "test")
			if err != nil {
				t.Fatalf("GetCommitment: %v", err)
			}
			if got.Status != tc.wantPublic {
				t.Errorf("Status = %q, want %q", got.Status, tc.wantPublic)
			}
		})
	}
}

// TestListMandateCommitments proves the listing pages stably newest-first,
// filters on the PUBLIC status (so "active" catches offered and conditional
// rows too), and never crosses mandate, mode, or organization boundaries.
func TestListMandateCommitments(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, actorID, mandateID := seedSemanticMandate(t, store)

	base := time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC)
	statuses := []struct {
		status     string
		resolution string
	}{
		{status: "offered"},
		{status: "conditional"},
		{status: "active"},
		{status: "discharged", resolution: "fulfilled"},
		{status: "breached"},
	}
	inserted := make([]string, len(statuses))
	for i, st := range statuses {
		c := commitmentFixture(orgID, actorID, mandateID, st.status, st.resolution, base.Add(time.Duration(i)*time.Second))
		if err := store.CreateCommitment(ctx, c); err != nil {
			t.Fatalf("CreateCommitment %d: %v", i, err)
		}
		inserted[i] = c.ID
	}

	// A second mandate in the same org must stay invisible to the listing.
	_, otherActor, otherMandate := seedSemanticMandate(t, store)
	other := commitmentFixture(orgID, otherActor, otherMandate, "active", "", base)
	if err := store.CreateCommitment(ctx, other); err != nil {
		t.Fatalf("CreateCommitment other mandate: %v", err)
	}

	t.Run("newest first and complete", func(t *testing.T) {
		rows, err := store.ListMandateCommitments(ctx, orgID, "test", mandateID, nil, 10, nil, nil)
		if err != nil {
			t.Fatalf("ListMandateCommitments: %v", err)
		}
		if len(rows) != len(inserted) {
			t.Fatalf("len = %d, want %d", len(rows), len(inserted))
		}
		for i, row := range rows {
			if want := inserted[len(inserted)-1-i]; row.ID != want {
				t.Errorf("rows[%d].ID = %s, want %s", i, row.ID, want)
			}
		}
	})

	t.Run("cursor resumes strictly after", func(t *testing.T) {
		first, err := store.ListMandateCommitments(ctx, orgID, "test", mandateID, nil, 2, nil, nil)
		if err != nil {
			t.Fatalf("first page: %v", err)
		}
		last := first[len(first)-1]
		rest, err := store.ListMandateCommitments(ctx, orgID, "test", mandateID, nil, 10, &last.CreatedAt, &last.ID)
		if err != nil {
			t.Fatalf("second page: %v", err)
		}
		if len(first)+len(rest) != len(inserted) {
			t.Fatalf("pages = %d + %d, want %d total", len(first), len(rest), len(inserted))
		}
		if rest[0].ID == last.ID {
			t.Error("second page repeats the cursor row")
		}
	})

	t.Run("filter is over public status", func(t *testing.T) {
		rows, err := store.ListMandateCommitments(ctx, orgID, "test", mandateID, []string{"active"}, 10, nil, nil)
		if err != nil {
			t.Fatalf("filtered list: %v", err)
		}
		// offered, conditional, and active all project to active.
		if len(rows) != 3 {
			t.Fatalf("active rows = %d, want 3", len(rows))
		}
		for _, row := range rows {
			if row.Status != "active" {
				t.Errorf("row %s status = %q, want active", row.ID, row.Status)
			}
		}
	})

	t.Run("scoped to mandate, mode, and org", func(t *testing.T) {
		for name, args := range map[string][3]string{
			"other mandate stays invisible": {orgID, "test", otherMandate},
			"wrong mode sees nothing":       {orgID, "live", mandateID},
			"wrong org sees nothing":        {ids.New("org"), "test", mandateID},
		} {
			rows, err := store.ListMandateCommitments(ctx, args[0], args[1], args[2], nil, 10, nil, nil)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			want := 0
			if name == "other mandate stays invisible" {
				want = 1
			}
			if len(rows) != want {
				t.Errorf("%s: len = %d, want %d", name, len(rows), want)
			}
		}
	})

	t.Run("get refuses foreign scope", func(t *testing.T) {
		if _, err := store.GetCommitment(ctx, inserted[0], orgID, "live"); !errors.Is(err, ErrNotFound) {
			t.Errorf("wrong-mode get error = %v, want ErrNotFound", err)
		}
		if _, err := store.GetCommitment(ctx, ids.New("cmt"), orgID, "test"); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown-id get error = %v, want ErrNotFound", err)
		}
	})
}

// TestEvidenceReads proves evidence reads round-trip their metadata, page
// newest-first with a strict cursor, keep null size/hash as null, and stay
// inside the caller's tenant scope. ContentRef is storage-internal; nothing
// here leaks it publicly — the view layer's test pins that.
func TestEvidenceReads(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	orgID, _, mandateID := seedSemanticMandate(t, store)

	base := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	size := int64(184220)
	sha := "7c222fb2927d828af22f592134e8932480637c0d4c64d0a3fa8f0b1f7c8896f7"
	ref := "blob://evidence/1"
	cited := seedArtifact(t, store, orgID, mandateID, base)
	page := 2
	full := Evidence{
		ID: ids.New("evd"), OrgID: orgID, Mode: "test", MandateID: mandateID,
		Type: "document", Title: "Acme revised proposal", ContentType: "application/pdf",
		SizeBytes: &size, SHA256: &sha, Source: "email message msg_8472",
		ContentRef: &ref, ProducedBy: "ingress", CreatedAt: base,
		ArtifactID: cited.ID, Locator: artifact.Locator{ArtifactID: cited.ID, Page: &page, CharStart: 10, CharEnd: 40},
		Excerpt: "not required to repay", CreatedBy: "resolver",
		Quality: epistemic.Quality{
			SourceClass: epistemic.SourceSignedAgreement, Authenticity: epistemic.AuthenticityVerifiedOrigin,
			Directness: epistemic.DirectnessPrimary,
		},
		Classification: artifact.ClassificationConfidential, OriginGroup: "object:" + sha,
	}
	bare := Evidence{
		ID: ids.New("evd"), OrgID: orgID, Mode: "test", MandateID: mandateID,
		Type: "recording", Title: "Call with Acme", ProducedBy: "execution",
		CreatedAt:  base.Add(time.Second),
		ArtifactID: cited.ID, Locator: artifact.Locator{WholeDocument: true},
	}
	for _, e := range []Evidence{full, bare} {
		if err := store.CreateEvidence(ctx, e); err != nil {
			t.Fatalf("CreateEvidence %s: %v", e.ID, err)
		}
	}

	t.Run("round trip", func(t *testing.T) {
		got, err := store.GetEvidence(ctx, full.ID, orgID, "test")
		if err != nil {
			t.Fatalf("GetEvidence: %v", err)
		}
		if got.Title != full.Title || got.Type != full.Type || got.ContentType != full.ContentType ||
			got.Source != full.Source || got.ProducedBy != full.ProducedBy {
			t.Errorf("got %+v, want fields of %+v", got, full)
		}
		if got.SizeBytes == nil || *got.SizeBytes != size || got.SHA256 == nil || *got.SHA256 != sha {
			t.Errorf("size/hash = %v/%v, want %d/%s", got.SizeBytes, got.SHA256, size, sha)
		}
		if got.ContentRef == nil || *got.ContentRef != ref {
			t.Errorf("ContentRef = %v, want %s", got.ContentRef, ref)
		}
		if got.ArtifactID != cited.ID || got.Locator.Page == nil || *got.Locator.Page != 2 ||
			got.Locator.CharStart != 10 || got.Locator.CharEnd != 40 || got.Locator.ArtifactID != cited.ID {
			t.Errorf("span = artifact %s locator %+v, want %s page 2 chars 10-40", got.ArtifactID, got.Locator, cited.ID)
		}
		if got.Quality.SourceClass != epistemic.SourceSignedAgreement || got.Quality.Authenticity != epistemic.AuthenticityVerifiedOrigin ||
			got.Classification != artifact.ClassificationConfidential || got.CreatedBy != "resolver" || got.Excerpt != full.Excerpt {
			t.Errorf("quality/classification/created_by/excerpt = %+v/%s/%s/%q", got.Quality, got.Classification, got.CreatedBy, got.Excerpt)
		}
	})

	t.Run("a locator that addresses nothing is refused", func(t *testing.T) {
		err := store.CreateEvidence(ctx, Evidence{
			ID: ids.New("evd"), OrgID: orgID, Mode: "test", MandateID: mandateID,
			Type: "document", Title: "x", ProducedBy: "execution", CreatedAt: base,
			ArtifactID: cited.ID,
		})
		if err == nil {
			t.Fatal("CreateEvidence accepted an empty locator")
		}
	})

	t.Run("null size and hash stay null", func(t *testing.T) {
		got, err := store.GetEvidence(ctx, bare.ID, orgID, "test")
		if err != nil {
			t.Fatalf("GetEvidence: %v", err)
		}
		if got.SizeBytes != nil || got.SHA256 != nil || got.ContentRef != nil {
			t.Errorf("nullable fields = %v/%v/%v, want all nil", got.SizeBytes, got.SHA256, got.ContentRef)
		}
	})

	t.Run("pages newest first with strict cursor", func(t *testing.T) {
		first, err := store.ListMandateEvidence(ctx, orgID, "test", mandateID, 1, nil, nil)
		if err != nil {
			t.Fatalf("first page: %v", err)
		}
		if len(first) != 1 || first[0].ID != bare.ID {
			t.Fatalf("first page = %+v, want just %s", first, bare.ID)
		}
		rest, err := store.ListMandateEvidence(ctx, orgID, "test", mandateID, 10, &first[0].CreatedAt, &first[0].ID)
		if err != nil {
			t.Fatalf("second page: %v", err)
		}
		if len(rest) != 1 || rest[0].ID != full.ID {
			t.Fatalf("second page = %+v, want just %s", rest, full.ID)
		}
	})

	t.Run("scoped to tenant", func(t *testing.T) {
		if _, err := store.GetEvidence(ctx, full.ID, orgID, "live"); !errors.Is(err, ErrNotFound) {
			t.Errorf("wrong-mode get error = %v, want ErrNotFound", err)
		}
		rows, err := store.ListMandateEvidence(ctx, ids.New("org"), "test", mandateID, 10, nil, nil)
		if err != nil {
			t.Fatalf("foreign-org list: %v", err)
		}
		if len(rows) != 0 {
			t.Errorf("foreign-org list len = %d, want 0", len(rows))
		}
	})
}
