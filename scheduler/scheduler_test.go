package scheduler_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
	// Pure-Go SQLite backend (modernc.org/sqlite). Registering it lets these
	// tests checkpoint DBOS state to a temp file with no external service and no
	// cgo, so the durable spine is exercised on every `go test` run.
	_ "github.com/dbos-inc/dbos-transact-golang/dbos/driver/sqlite"

	"github.com/shadwayhq/shadway-runtime/scheduler"
)

// newTestRuntime constructs a launched Runtime backed by a fresh SQLite file
// under the test's temp dir, and registers cleanup. Each test gets an isolated
// database, so tests do not share state and can run in parallel.
func newTestRuntime(t *testing.T) *scheduler.Runtime {
	t.Helper()
	dbURL := "sqlite:" + filepath.Join(t.TempDir(), "dbos.sqlite")
	rt, err := scheduler.New(context.Background(), scheduler.Config{
		AppName:           "scheduler-test",
		AppVersion:        "test",
		SystemDatabaseURL: dbURL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return rt
}

// --- Pure validation (no database) -------------------------------------------

func TestNewValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cfg  scheduler.Config
	}{
		{"missing app name", scheduler.Config{SystemDatabaseURL: "sqlite::memory:"}},
		{"missing database url", scheduler.Config{AppName: "x"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// A validation failure must be reported before any I/O, so a nil
			// context is a fine, fast way to prove no connection was attempted.
			if _, err := scheduler.New(context.Background(), tc.cfg); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

// --- Durable lifecycle and primitives (SQLite-backed) ------------------------

// stepThenSleepThenRecv exercises the three primitives a real task relies on in
// one durable workflow: a step (the only place I/O may happen), a durable sleep,
// and a durable receive that blocks until [scheduler.Wake] delivers a message.
// Its result encodes all three so the test can assert each ran.
func stepThenSleepThenRecv(ctx dbos.Context, _ string) (string, error) {
	greeting, err := dbos.RunAsStep(ctx, func(context.Context) (string, error) {
		return "hi", nil
	})
	if err != nil {
		return "", err
	}
	if _, err := dbos.Sleep(ctx, 20*time.Millisecond); err != nil {
		return "", err
	}
	name, err := dbos.Recv[string](ctx, wakeTopic, 15*time.Second)
	if err != nil {
		return "", err
	}
	return greeting + ":" + name, nil
}

const wakeTopic = "greet"

func TestRuntimeLifecycleAndPrimitives(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)

	// Registration MUST precede Start; the runtime is not yet launched here.
	dbos.RegisterWorkflow(rt.DBOS(), stepThenSleepThenRecv)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A fixed workflow ID lets an out-of-workflow caller address this run by name.
	const wfID = "greet-1"
	handle, err := dbos.RunWorkflow(rt.DBOS(), stepThenSleepThenRecv, "",
		dbos.WithWorkflowID(wfID))
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}

	// Wake the parked workflow from outside it. Delivery is durable, so this is
	// correct even though it may race ahead of the workflow reaching its Recv.
	if err := scheduler.Wake(rt, wfID, wakeTopic, "world"); err != nil {
		t.Fatalf("Wake: %v", err)
	}

	result, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if want := "hi:world"; result != want {
		t.Fatalf("workflow result = %q, want %q", result, want)
	}
}

// TestStartIsSingleUse verifies the documented contract that Start runs exactly
// once: a second Start is rejected and does not disturb the running engine.
func TestStartIsSingleUse(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	if err := rt.Start(); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if err := rt.Start(); err == nil {
		t.Fatal("second Start: expected an error, got nil")
	}
}

// TestConcurrencyQueueValidation covers the footgun guard: a concurrency cap of
// zero must be rejected, because DBOS reads an unset global limit as "unbounded"
// — the opposite of a cap.
func TestConcurrencyQueueValidation(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	if _, err := rt.ConcurrencyQueue("", 1); err == nil {
		t.Error("empty queue name: expected an error, got nil")
	}
	if _, err := rt.ConcurrencyQueue("q", 0); err == nil {
		t.Error("zero global limit: expected an error, got nil")
	}
}

// TestConcurrencyQueueRunsWork proves the enqueue path itself: workflows placed
// on a globally-capped queue all run to completion and return correct results.
func TestConcurrencyQueueRunsWork(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	dbos.RegisterWorkflow(rt.DBOS(), identityWorkflow)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	queue, err := rt.ConcurrencyQueue("work", 2)
	if err != nil {
		t.Fatalf("ConcurrencyQueue: %v", err)
	}

	const n = 5
	handles := make([]dbos.WorkflowHandle[int], n)
	for i := range n {
		h, err := dbos.RunWorkflow(rt.DBOS(), identityWorkflow, i, dbos.WithQueue(queue))
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		handles[i] = h
	}
	for i, h := range handles {
		got, err := h.GetResult()
		if err != nil {
			t.Fatalf("result %d: %v", i, err)
		}
		if got != i {
			t.Errorf("result %d = %d, want %d", i, got, i)
		}
	}
}

func identityWorkflow(_ dbos.Context, i int) (int, error) { return i, nil }

func receiveAtMostOnce(ctx dbos.Context, _ string) (string, error) {
	first, err := dbos.Recv[string](ctx, "once", 5*time.Second)
	if err != nil {
		return "", err
	}
	if second, err := dbos.Recv[string](ctx, "once", 150*time.Millisecond); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return first, nil
		}
		return "", err
	} else {
		return "duplicate:" + second, nil
	}
}

func TestWakeIdempotencyKeyDeliversAtMostOnce(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	dbos.RegisterWorkflow(rt.DBOS(), receiveAtMostOnce)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const wfID = "wake-once"
	handle, err := dbos.RunWorkflow(rt.DBOS(), receiveAtMostOnce, "", dbos.WithWorkflowID(wfID))
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	if err := scheduler.Wake(rt, wfID, "once", "first-payload", "provider:event-1"); err != nil {
		t.Fatalf("first Wake: %v", err)
	}
	if err := scheduler.Wake(rt, wfID, "once", "conflicting-retry", "provider:event-1"); err != nil {
		t.Fatalf("retry Wake: %v", err)
	}
	got, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got != "first-payload" {
		t.Fatalf("received %q, want the first payload exactly once", got)
	}
}

func TestWakeIdempotencyKeyIsAtomicUnderConcurrency(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	dbos.RegisterWorkflow(rt.DBOS(), receiveAtMostOnce)
	if err := rt.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	const wfID = "wake-concurrent-once"
	handle, err := dbos.RunWorkflow(rt.DBOS(), receiveAtMostOnce, "", dbos.WithWorkflowID(wfID))
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	start := make(chan struct{})
	errs := make(chan error, 16)
	for range 16 {
		go func() {
			<-start
			errs <- scheduler.Wake(rt, wfID, "once", "payload", "provider:event-concurrent")
		}()
	}
	close(start)
	for range 16 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Wake: %v", err)
		}
	}
	got, err := handle.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	if got != "payload" {
		t.Fatalf("received %q, want one payload", got)
	}
}

// TestWakeValidation covers the out-of-workflow send guards.
func TestWakeValidation(t *testing.T) {
	t.Parallel()
	rt := newTestRuntime(t)
	if err := scheduler.Wake(rt, "", "topic", "msg"); err == nil {
		t.Error("empty target: expected an error, got nil")
	}
	if err := scheduler.Wake(rt, "wf", "", "msg"); err == nil {
		t.Error("empty topic: expected an error, got nil")
	}
	if err := scheduler.Wake(rt, "wf", "topic", "msg", ""); err == nil {
		t.Error("empty idempotency key: expected an error, got nil")
	}
	if err := scheduler.Wake(rt, "wf", "topic", "msg", "a", "b"); err == nil {
		t.Error("multiple idempotency keys: expected an error, got nil")
	}
}
