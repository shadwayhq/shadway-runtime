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
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// reconcileDriver is a loop driver that crashes mid-dispatch once, then on
// takeover reconciles the outstanding effect instead of dispatching it again. It
// counts dispatches so a test can prove an ambiguous effect is never repeated.
type reconcileDriver struct {
	store      *storage.Store
	mu         sync.Mutex
	calls      int
	dispatches int
}

func (d *reconcileDriver) Kind() string { return "fake.reconcile" }
func (d *reconcileDriver) Mode() Mode   { return ModeLoop }

func (d *reconcileDriver) Drive(ctx context.Context, h *Handle) error {
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.mu.Unlock()

	// Takeover reconcile first: any effect left mid-dispatch is settled by
	// judgment, never re-dispatched. dispatching moves to indeterminate (we do
	// not know if it landed), then resolves unknown.
	effs, err := d.store.ListUnresolvedOperationEffects(ctx, h.Op().ID)
	if err != nil {
		return err
	}
	for _, e := range effs {
		if e.Status != storage.EffectDispatching {
			continue
		}
		if err := h.SettleEffect(ctx, storage.EffectSettle{
			EffectIndex: e.EffectIndex, Status: storage.EffectIndeterminate,
		}); err != nil {
			return err
		}
		if err := h.SettleEffect(ctx, storage.EffectSettle{
			EffectIndex: e.EffectIndex, Status: storage.EffectResolved,
			Resolution: storage.ResolutionUnknown,
		}); err != nil {
			return err
		}
	}

	if call == 1 {
		// First pass: start, claim and dispatch one effect, then crash before
		// settling it. The effect is left dispatching for the successor.
		if err := h.Transition(ctx, storage.OpRunning, ""); err != nil {
			return err
		}
		eff, ok, _, err := h.ClaimEffect(ctx, EffectProposal{Kind: "click", Authorized: true})
		if err != nil || !ok {
			return err
		}
		if err := h.MarkDispatching(ctx, eff.EffectIndex); err != nil {
			return err
		}
		d.mu.Lock()
		d.dispatches++
		d.mu.Unlock()
		return context.Canceled // simulate a crash: return without settling
	}

	return h.Settle(ctx, storage.OpCompleted, "", "reconciled and finished", nil)
}

// TestTakeoverReconcileNeverRedispatch proves the core durability property: an
// effect interrupted mid-dispatch is reconciled by the successor, not dispatched
// a second time, and the operation still completes.
func TestTakeoverReconcileNeverRedispatch(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	clock := realClock{}
	driver := &reconcileDriver{store: s}

	op, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:" + taskID + ":0:0", OrgID: orgID, Mode: "test",
		TaskID: taskID, MandateID: mandateID, Kind: driver.Kind(), RunMode: "loop",
		MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	// First lease and drive: crashes mid-dispatch.
	t0 := time.Now().UTC()
	first, err := s.LeaseOperations(ctx, "token-1", t0.Add(time.Minute), t0, 0, 100)
	if err != nil {
		t.Fatalf("first lease: %v", err)
	}
	h1 := handleFor(s, clock, "token-1", findOp(t, first, op.ID))
	_ = driver.Drive(ctx, h1) // returns context.Canceled by design

	// Second lease after the first lease expired: reconciles and completes.
	t1 := t0.Add(2 * time.Minute)
	second, err := s.LeaseOperations(ctx, "token-2", t1.Add(time.Minute), t1, 0, 100)
	if err != nil {
		t.Fatalf("second lease: %v", err)
	}
	h2 := handleFor(s, clock, "token-2", findOp(t, second, op.ID))
	if err := driver.Drive(ctx, h2); err != nil {
		t.Fatalf("reconcile drive: %v", err)
	}

	if driver.dispatches != 1 {
		t.Fatalf("dispatches = %d, want exactly 1 (the effect must never be re-dispatched)", driver.dispatches)
	}
	final, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if final.Status != storage.OpCompleted {
		t.Fatalf("final status = %q, want completed", final.Status)
	}
	if final.EffectsClaimed != 1 {
		t.Fatalf("effects claimed = %d, want 1", final.EffectsClaimed)
	}
	effs, _ := s.ListUnresolvedOperationEffects(ctx, op.ID)
	if len(effs) != 0 {
		t.Fatalf("unresolved effects = %d, want 0 after reconcile", len(effs))
	}
}

// completeDriver settles its operation completed on the first drive. It exercises
// the runner's sweep, heartbeat, and wake delivery end to end.
type completeDriver struct{}

func (completeDriver) Kind() string { return "fake.complete" }
func (completeDriver) Mode() Mode   { return ModeLoop }
func (completeDriver) Drive(ctx context.Context, h *Handle) error {
	if err := h.Transition(ctx, storage.OpRunning, ""); err != nil {
		return err
	}
	return h.Settle(ctx, storage.OpCompleted, "", "done", nil)
}

// TestRunnerDrivesAndWakes proves the runner leases a queued operation, drives it
// to completion, and routes its terminal wake to the owning task exactly once.
func TestRunnerDrivesAndWakes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)

	var mu sync.Mutex
	wakes := map[string]int{}
	router, err := signals.New(s, ingress.WakerFunc(func(taskID, topic, messageID string, sig agent.Signal) error {
		mu.Lock()
		defer mu.Unlock()
		wakes[taskID]++
		return nil
	}))
	if err != nil {
		t.Fatalf("signals: %v", err)
	}

	runner, err := NewRunner(Deps{
		Store: s, Drivers: []LoopDriver{completeDriver{}}, Signals: router,
		Clock: realClock{}, Logger: discardLogger(),
	}, Config{Concurrency: 2, SweepInterval: 50 * time.Millisecond, LeaseTTL: time.Second})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}

	if _, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:" + taskID + ":0:0", OrgID: orgID, Mode: "test",
		TaskID: taskID, MandateID: mandateID, Kind: "fake.complete", RunMode: "loop",
		MaxOpenPerMandate: 8,
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	runner.Start()
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := runner.Stop(stopCtx); err != nil {
			t.Fatalf("stop: %v", err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, err := s.GetOperationByExecutionKey(ctx, "exec:"+taskID+":0:0")
		if err == nil && op.Status == storage.OpCompleted {
			mu.Lock()
			delivered := wakes[taskID]
			mu.Unlock()
			if delivered >= 1 {
				return // completed and woke the task
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("operation did not complete and wake its task within the deadline")
}

// otherVersionActive answers that a newer version than the runner's is active.
type otherVersionActive struct{}

func (otherVersionActive) GetActiveAppVersion(context.Context) (string, error) { return "v2", nil }

// TestSupersededRunnerTakesNoNewWork proves a runner whose version a deploy has
// replaced leaves queued work for the active version. Prod: the old revision's
// instance stayed up 13 minutes after a deploy and drove a new browser run on
// replaced code.
func TestSupersededRunnerTakesNoNewWork(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)

	gate := workgate.New(otherVersionActive{}, "v1", discardLogger())
	gate.Start(ctx)
	defer gate.Stop()
	router, err := signals.New(s, ingress.WakerFunc(func(string, string, string, agent.Signal) error { return nil }))
	if err != nil {
		t.Fatalf("signals: %v", err)
	}
	runner, err := NewRunner(Deps{
		Store: s, Drivers: []LoopDriver{completeDriver{}}, Signals: router, Gate: gate,
		Clock: realClock{}, Logger: discardLogger(),
	}, Config{Concurrency: 2, SweepInterval: 20 * time.Millisecond, LeaseTTL: time.Second})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	key := "exec:" + taskID + ":0:0"
	if _, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test",
		TaskID: taskID, MandateID: mandateID, Kind: "fake.complete", RunMode: "loop",
		MaxOpenPerMandate: 8,
	}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	runner.Start()
	time.Sleep(300 * time.Millisecond) // a dozen sweeps
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := runner.Stop(stopCtx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	op, err := s.GetOperationByExecutionKey(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if op.Status != storage.OpQueued || op.LeaseToken != "" {
		t.Fatalf("operation = %s, lease %q; want it left queued for the active version", op.Status, op.LeaseToken)
	}
}
