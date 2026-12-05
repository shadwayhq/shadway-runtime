package browserbind

import (
	"context"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// opDriveFixture builds the operation runner and the browser OpDriver over the
// drive suite's fakes, so a browser run placed as a durable operation can be
// driven end to end.
type opDriveFixture struct {
	store    *storage.Store
	runner   *operation.Runner
	sessions *fakeSessions
	waker    *capturingWaker
	taskID   string
	started  sync.Once
}

func newOpDriveFixture(t *testing.T, calls ...modeldriver.Completion) *opDriveFixture {
	return newGuardedOpDriveFixture(t, nil, calls...)
}

// newGuardedOpDriveFixture is newOpDriveFixture with an optional effect guard wired,
// so a test can exercise the commit barrier. A nil guard keeps the pre-barrier
// behavior where consequential acts dispatch pre-authorized.
func newGuardedOpDriveFixture(t *testing.T, guard *operation.Guard, calls ...modeldriver.Completion) *opDriveFixture {
	t.Helper()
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

	taskID := seedRunnableTask(t, store, dsn)
	reg := modeldriver.NewRegistry()
	reg.Register("test", &scriptedDriver{calls: calls})
	clock := testClock{now: time.Now().UTC()}
	waker := &capturingWaker{}
	router, err := signals.New(store, waker)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Deps{Store: store, Clock: clock, Config: Config{
		SteelAPIKey: "unused", DefaultModel: "test/m", MaxSteps: 5, MaxMinutes: 15,
	}})
	if err != nil {
		t.Fatal(err)
	}
	sessions := &fakeSessions{currentURL: "https://portal.example.com"}
	opDriver := b.NewOpDriver(OpDriverDeps{Sessions: sessions, Reasoner: b.NewReasoner(reg)})
	runner, err := operation.NewRunner(operation.Deps{
		Store: store, Drivers: []operation.LoopDriver{opDriver}, Signals: router,
		EffectGuard: guard,
		Clock:       clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, operation.Config{Concurrency: 2, SweepInterval: 25 * time.Millisecond, LeaseTTL: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return &opDriveFixture{store: store, runner: runner, sessions: sessions, waker: waker, taskID: taskID}
}

// place dual-writes a browser run and its operation row through the same adapter
// the channel uses, returning the execution key and the public operation id.
func (f *opDriveFixture) place(t *testing.T) (execKey, opID string) {
	t.Helper()
	execKey = "exec:" + f.taskID + ":0:0"
	rec := browser.RunRecord{
		OperationID: execKey, TaskID: f.taskID, Status: browser.RunQueued,
		Objective: "check the portal", StartURL: "https://portal.example.com",
		MaxSteps: 5, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
	}
	adapter := &runStore{store: f.store, defaultModel: "test/m"}
	out, _, err := adapter.ClaimRun(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if out.RootOperationID == "" {
		t.Fatal("placement did not link an operation")
	}
	return execKey, out.RootOperationID
}

// TestOpDriverHappyPath proves the operation runner drives a placed browser run
// to completion through the OpDriver: the effects land, the operation settles
// completed and wakes the task, and the browser_runs view is mirrored.
func TestOpDriverHappyPath(t *testing.T) {
	f := newOpDriveFixture(t,
		toolCall("click", map[string]any{"x": 10, "y": 20}),
		toolCall("type", map[string]any{"text": "PO-1042"}),
		toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}),
	)
	execKey, opID := f.place(t)

	f.runner.Start()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := f.runner.Stop(ctx); err != nil {
			t.Fatalf("stop: %v", err)
		}
	}()

	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	var op storage.Operation
	for time.Now().Before(deadline) {
		var err error
		op, err = f.store.GetOperation(ctx, opID)
		if err == nil && storage.OperationTerminal(op.Status) && f.waker.count() >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if op.Status != storage.OpCompleted {
		t.Fatalf("operation status = %q, want completed", op.Status)
	}
	if op.EffectsClaimed != 2 {
		t.Fatalf("effects claimed = %d, want 2 (click, type)", op.EffectsClaimed)
	}
	if f.waker.count() < 1 {
		t.Fatal("task was not woken after completion")
	}
	if kinds := f.sessions.actKinds(); len(kinds) != 2 {
		t.Fatalf("acts dispatched = %d, want 2", len(kinds))
	}

	// The public run view is mirrored just after the operation settles, so
	// wait for it rather than read it the instant the operation is done.
	var run storage.BrowserRun
	var err error
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if run, err = f.store.GetBrowserRun(ctx, execKey); err == nil && run.Status == browser.RunCompleted {
			break
		}
	}
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.Status != browser.RunCompleted {
		t.Fatalf("mirrored browser_runs status = %q, want completed", run.Status)
	}
	if run.ResultSummary != "PO-1042 ships Friday" {
		t.Fatalf("mirrored summary = %q", run.ResultSummary)
	}
	if run.RootOperationID != opID {
		t.Fatalf("browser_runs root operation = %q, want %q", run.RootOperationID, opID)
	}
}
