package operation

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestRunnerActsOnKicksWithoutTheSweep proves an operation starts on a sweep
// kick and wakes its task as soon as it settles, with the periodic sweep pushed
// out of reach. Before the kicks, each step waited up to a full sweep interval.
func TestRunnerActsOnKicksWithoutTheSweep(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)

	woke := make(chan struct{}, 1)
	router, err := signals.New(s, ingress.WakerFunc(func(id, _, _ string, _ agent.Signal) error {
		if id == taskID {
			select {
			case woke <- struct{}{}:
			default:
			}
		}
		return nil
	}))
	if err != nil {
		t.Fatalf("signals: %v", err)
	}
	runner, err := NewRunner(Deps{
		Store: s, Drivers: []LoopDriver{completeDriver{}}, Signals: router,
		Clock: realClock{}, Logger: discardLogger(),
	}, Config{Concurrency: 2, SweepInterval: time.Hour, LeaseTTL: time.Minute})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	runner.Start()
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Errorf("stop: %v", err)
		}
	})

	if _, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:" + taskID + ":0:0", OrgID: orgID, Mode: "test",
		TaskID: taskID, MandateID: mandateID, Kind: "fake.complete", RunMode: "loop",
		MaxOpenPerMandate: 8,
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	runner.SweepNow()

	select {
	case <-woke:
	case <-time.After(3 * time.Second):
		t.Fatal("the settled operation did not wake its task without a sweep tick")
	}
}

// TestOperationRowsNotifyTheRunners proves the database itself announces a
// leasable operation and a parent wake, so a worker hears about work another
// process wrote.
func TestOperationRowsNotifyTheRunners(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)

	listener, err := s.Listen(ctx, discardLogger(), storage.ChannelOperationKick)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(listener.Close)

	var mu sync.Mutex
	heard := map[string]bool{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for n := range listener.Notifications() {
			mu.Lock()
			heard[n.Payload] = true
			mu.Unlock()
		}
	}()
	waitFor := func(payload string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := heard[payload]
			mu.Unlock()
			if ok {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("no %q notification", payload)
	}

	op, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:" + taskID + ":0:0", OrgID: orgID, Mode: "test",
		TaskID: taskID, MandateID: mandateID, Kind: "fake.complete", RunMode: "loop",
		MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	waitFor(storage.OperationKickSweep)

	now := time.Now().UTC()
	leased, err := s.LeaseOperations(ctx, "token-kick", now.Add(time.Minute), now, 0, 100)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	h := handleFor(s, realClock{}, "token-kick", findOp(t, leased, op.ID))
	if err := (completeDriver{}).Drive(ctx, h); err != nil {
		t.Fatalf("drive: %v", err)
	}
	waitFor(storage.OperationKickWakes)
}
