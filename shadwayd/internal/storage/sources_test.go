package storage_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestSourceInstances(t *testing.T) {
	pool := dbtest.Pool(t)
	db, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(db.Close)
	tn := dbtest.SeedTenant(t, pool)
	ctx := context.Background()
	now := time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC)

	builtin := storage.SourceInstance{Mode: "test", Instance: source.Instance{
		ID: source.PublicWebInstanceID(tn.OrgID, "test"), OrgID: tn.OrgID, Kind: source.KindPublicWeb,
		Status: source.StatusRequiresAction, Descriptor: source.Descriptor{Kind: source.KindPublicWeb},
		DisplayName: "Public web", CreatedAt: now,
	}}
	gmail := storage.SourceInstance{Mode: "test", Instance: source.Instance{
		ID: ids.New("src"), OrgID: tn.OrgID, Kind: source.KindGmail, ConnectionID: "mr_1",
		Status: source.StatusActive, Scope: source.Scope{Include: map[string][]string{"labels": {"UIC"}}},
		Descriptor: source.Descriptor{Kind: source.KindGmail}, CreatedAt: now.Add(time.Second), LastVerifiedAt: now,
	}}
	for _, si := range []storage.SourceInstance{builtin, gmail, builtin} {
		if err := db.InsertSourceInstance(ctx, si); err != nil {
			t.Fatalf("insert %s: %v", si.Instance.ID, err)
		}
	}

	got, err := db.GetSourceInstance(ctx, gmail.Instance.ID, tn.OrgID, "test")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Instance.Scope.Include["labels"][0] != "UIC" || !got.Instance.LastVerifiedAt.Equal(now) || got.Mode != "test" {
		t.Errorf("round trip lost fields: %+v", got)
	}

	list, err := db.ListSourceInstances(ctx, tn.OrgID, "test")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].Instance.ID != builtin.Instance.ID {
		t.Errorf("list = %d rows, first %q; want 2 oldest first", len(list), list[0].Instance.ID)
	}

	byConn, err := db.FindSourceInstanceByConnection(ctx, tn.OrgID, "test", source.KindGmail, "mr_1")
	if err != nil || byConn.Instance.ID != gmail.Instance.ID {
		t.Errorf("find by connection = %+v, %v", byConn.Instance.ID, err)
	}

	got.Instance.Status = source.StatusDisabled
	got.UpdatedAt = now.Add(time.Minute)
	updated, err := db.UpdateSourceInstance(ctx, got)
	if err != nil || updated.Instance.Status != source.StatusDisabled {
		t.Errorf("update = %+v, %v", updated.Instance.Status, err)
	}

	if _, err := db.GetSourceInstance(ctx, gmail.Instance.ID, tn.OrgID, "live"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-mode read err = %v, want ErrNotFound", err)
	}
}

func TestRetrievalRequests(t *testing.T) {
	pool := dbtest.Pool(t)
	db, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	t.Cleanup(db.Close)
	tn := dbtest.SeedTenant(t, pool)
	ctx := context.Background()

	r := storage.RetrievalRequest{
		ID: ids.New("rtq"), OrgID: tn.OrgID, Mode: "test", TaskID: tn.TaskID, OperationID: "op_1",
		SourceInstanceID: "src_gmail_1", Kind: "search", Allowed: false, Reason: "no_source",
		RequestDigest: "7c222fb2927d828af22f592134e8932480637c0d4c64d0a3fa8f0b1f7c8896f7",
		CreatedAt:     time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC),
	}
	for range 2 {
		if err := db.InsertRetrievalRequest(ctx, r); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	rows, err := db.ListRetrievalRequests(ctx, tn.TaskID, tn.OrgID, "test")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].Reason != "no_source" || rows[0].Allowed {
		t.Errorf("rows = %+v; want one denied request", rows)
	}
}
