package sourcebind_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/retrieval"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// TestRetrieverOverUploads runs the core retriever through the registry and
// the upload source against Postgres: an uploaded file is found by search
// and fetch resolves to the artifact that already exists, without a new
// artifact or blob.
func TestRetrieverOverUploads(t *testing.T) {
	pool := dbtest.Pool(t)
	db, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(db.Close)
	tn := dbtest.SeedTenant(t, pool)
	ctx := context.Background()
	clock := fixedClock{time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)}
	objects := memstore.New()
	artifacts, err := artifactstore.New(artifactstore.Deps{DB: db, Objects: objects, Clock: clock},
		artifactstore.Config{MaxBytes: 1 << 20, MaxInlineTextBytes: 1 << 16, SignedURLTTL: time.Minute})
	if err != nil {
		t.Fatalf("artifactstore.New: %v", err)
	}
	catalog := sourcecatalog.New(db, clock, sourcecatalog.Options{})
	if err := catalog.EnsureBuiltins(ctx, tn.OrgID, "test"); err != nil {
		t.Fatalf("EnsureBuiltins: %v", err)
	}
	humanID := source.HumanInstanceID(tn.OrgID, "test")
	inst, err := catalog.Get(ctx, tn.OrgID, "test", humanID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	scope := artifact.Scope{OrgID: tn.OrgID, Mode: "test", MandateID: tn.MandateID}

	// The upload, stored the way the API's Upload use-case stores it.
	uploaded, err := artifacts.Ingest(ctx, artifact.Create{
		ID: ids.New("art"), Scope: scope, TaskID: tn.TaskID, OperationID: "upload:" + tn.MandateID,
		Kind: artifact.KindDocument, MediaType: "text/plain; charset=utf-8", Filename: "registration-agreement.txt",
		Source: artifact.Source{SourceInstanceID: humanID, RetrievedAt: clock.Now(),
			Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential}},
	}, artifact.Pending{
		Kind: artifact.KindDocument, MediaType: "text/plain; charset=utf-8", Filename: "registration-agreement.txt",
		Source: artifact.Source{SourceInstanceID: humanID, RetrievedAt: clock.Now(),
			Security: artifact.SourceSecurity{Classification: artifact.ClassificationConfidential}},
		Content: artifact.FromBytes([]byte("The student agrees to the withdrawal and refund schedule.")),
	})
	if err != nil {
		t.Fatalf("Ingest upload: %v", err)
	}
	objectsBefore := objects.Len()

	r, err := retrieval.New(retrieval.Deps{
		Sources: sourcebind.New(db), Artifacts: artifacts, Clock: clock,
		NewArtifactID: func(op string) string { return ids.Derived("art", op, 0) },
	})
	if err != nil {
		t.Fatalf("retrieval.New: %v", err)
	}
	call := retrieval.Call{
		Mandate:  shadway.Mandate{Version: 1, Sources: []shadway.SourceGrant{{SourceInstanceID: humanID}}},
		Bindings: []shadway.SourceBinding{{SourceInstanceID: humanID}},
		Instance: inst.Instance, Scope: scope, TaskID: tn.TaskID, OperationID: "op:" + tn.MandateID,
	}

	res, rec, err := r.Search(ctx, call, source.SearchRequest{Query: "withdrawal refund"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Ref.ExternalID != uploaded.Artifact.ID {
		t.Fatalf("candidates = %+v, want the upload", res.Candidates)
	}
	if res.Candidates[0].Security.Classification != artifact.ClassificationConfidential {
		t.Errorf("candidate security = %+v; want the upload's classification carried", res.Candidates[0].Security)
	}
	if !rec.Allowed || rec.CandidateCount != 1 {
		t.Errorf("search record = %+v", rec)
	}

	got, frec, err := r.Fetch(ctx, call, res.Candidates[0].Ref, source.FetchOptions{})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got.ID != uploaded.Artifact.ID || frec.ArtifactID != uploaded.Artifact.ID {
		t.Errorf("fetch resolved to %q, record %q; want the existing upload %q", got.ID, frec.ArtifactID, uploaded.Artifact.ID)
	}
	if objects.Len() != objectsBefore {
		t.Errorf("fetch wrote %d new objects; an upload fetch must store nothing", objects.Len()-objectsBefore)
	}

	// A ref to another mandate's artifact is not found, even inside the org.
	other := dbtest.SeedTenant(t, pool)
	otherScope := artifact.Scope{OrgID: other.OrgID, Mode: "test", MandateID: other.MandateID}
	otherCall := call
	otherCall.Scope = otherScope
	_, frec, err = r.Fetch(ctx, otherCall, res.Candidates[0].Ref, source.FetchOptions{})
	if !errors.Is(err, source.ErrNotFound) || frec.Error != "not_found" {
		t.Errorf("cross-mandate fetch err = %v, record = %+v; want not_found", err, frec)
	}

	// A kind with no adapter fails closed and is recorded as failed.
	call.Instance.Kind = source.KindSlack
	_, rec, err = r.Search(ctx, call, source.SearchRequest{Query: "x"})
	if !errors.Is(err, sourcebind.ErrNoAdapter) || rec.Error != "failed" {
		t.Errorf("no-adapter err = %v, record = %+v", err, rec)
	}
}
