package app

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestFoundActionsSyncsAWorkspaceOnce(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open seed pool: %v", err)
	}
	t.Cleanup(pool.Close)
	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Actions Org", "2026-10-09", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	lastWrite := func() time.Time {
		t.Helper()
		var at time.Time
		if err := pool.QueryRow(ctx, `select max(updated_at) from capabilities where org_id = $1 and mode = 'test'`, orgID).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}

	clock := time.Now()
	f := &foundActions{store: store, now: func() time.Time { return clock }}
	if err := f.Ensure(ctx, orgID, "test"); err != nil {
		t.Fatal(err)
	}
	c, err := store.GetCapabilityByName(ctx, actionsbind.ActionSearch, orgID, "test")
	if err != nil || c.ExecutionMode != "available" {
		t.Fatalf("actions.search = %+v, %v; want it registered and available", c, err)
	}
	synced := lastWrite()
	if err := f.Ensure(ctx, orgID, "test"); err != nil {
		t.Fatal(err)
	}
	if got := lastWrite(); !got.Equal(synced) {
		t.Fatalf("second Ensure wrote at %v after the sync at %v; want no write", got, synced)
	}

	// Past the TTL the workspace is synced again.
	clock = clock.Add(foundActionsTTL)
	if err := f.Ensure(ctx, orgID, "test"); err != nil {
		t.Fatal(err)
	}
	if got := lastWrite(); !got.After(synced) {
		t.Fatalf("Ensure after the TTL left the last write at %v; want a new sync", got)
	}
}
