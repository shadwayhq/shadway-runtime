package browserbind

import (
	"context"
	"os"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestClaimRunCapsLiveSandboxSessionWithoutChangingSyntheticMode(t *testing.T) {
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
	adapter := &runStore{store: store, defaultModel: "test/m"}
	owner := ids.New("owner")

	for _, mode := range []string{"live", "test"} {
		taskID := seedRunnableTask(t, store, dsn, mode)
		scope, err := store.LoadMandateForTask(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ActivateSandboxPlan(ctx, scope.OrgID, owner); err != nil {
			t.Fatal(err)
		}
		record, inserted, err := adapter.ClaimRun(ctx, browser.RunRecord{
			OperationID: "exec:" + taskID + ":0:0", TaskID: taskID,
			Objective: "check the portal", StartURL: "https://portal.example.com",
			MaxSteps: 5, MaxMinutes: 45, ViewportWidth: 1280, ViewportHeight: 800,
			RequestHash: "bounded-browser-test",
		})
		if err != nil || !inserted {
			t.Fatalf("claim %s run: inserted=%t err=%v", mode, inserted, err)
		}
		want := 45
		if mode == "live" {
			want = 15
		}
		if record.MaxMinutes != want {
			t.Fatalf("%s run limit=%d, want %d", mode, record.MaxMinutes, want)
		}
	}
}
