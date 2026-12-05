package workgate

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestGateReadsTheDeployedVersion proves the gate follows the version a deploy
// names in the database: open for it, closed for every other runtime.
func TestGateReadsTheDeployedVersion(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Every runtime sharing this database reads the row: put it back as found.
	prev, prevErr := store.GetActiveAppVersion(ctx)
	t.Cleanup(func() {
		if prevErr == nil {
			_ = store.SetActiveAppVersion(context.Background(), prev)
			return
		}
		_, _ = pool.Exec(context.Background(), "delete from active_app_version")
	})

	if err := store.SetActiveAppVersion(ctx, "sha-new"); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for version, want := range map[string]bool{"sha-new": true, "sha-old": false} {
		g := New(store, version, logger)
		g.Start(ctx)
		if got := g.Open(); got != want {
			t.Fatalf("runtime %s: Open = %t, want %t", version, got, want)
		}
		g.Stop()
	}
}
