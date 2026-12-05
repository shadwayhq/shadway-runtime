package operation

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// clearInvocations empties the invocations table so a runner test is not starved by
// leftover queued work from earlier tests: the lease sweep is global across the
// shared database and leases oldest-first, so accumulated rows could crowd out a
// newly claimed one within a single kick's batch.
func clearInvocations(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv(storageEnvDatabaseURL))
	if err != nil {
		t.Fatalf("clear connect: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `delete from operation_invocations`); err != nil {
		t.Fatalf("clear invocations: %v", err)
	}
}

// fakeSettler completes each leased invocation through the store, so a runner test
// exercises leasing, concurrency, and the completion broadcast without the
// compile-and-authorize pipeline. The lease sweep is global across every operation
// in the shared test database, so calls counts only the target invocation; the
// runner still drives any leftover work the sweep leases.
type fakeSettler struct {
	store  *storage.Store
	target string
	calls  int64
}

func (f *fakeSettler) Settle(ctx context.Context, inv storage.OperationInvocation) (storage.OperationInvocation, error) {
	if f.target == "" || inv.ID == f.target {
		atomic.AddInt64(&f.calls, 1)
	}
	return f.store.CompleteOperationInvocation(ctx, storage.InvocationResult{
		ID: inv.ID, LeaseToken: inv.LeaseToken, Result: []byte(`{"ok":true}`), At: time.Now().UTC(),
	})
}

func startRunner(t *testing.T, s *storage.Store, settler invocationSettler) *InvocationRunner {
	t.Helper()
	// A long sweep interval proves the kick, not the tick, drives the low-latency path.
	r, err := newInvocationRunner(s, settler, realClock{}, discardLogger(), InvocationRunnerConfig{
		Concurrency: 4, SweepInterval: time.Hour, LeaseTTL: time.Minute, Batch: 16,
	})
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	r.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.Stop(ctx); err != nil {
			t.Errorf("stop runner: %v", err)
		}
	})
	return r
}

// TestInvocationRunnerKickDrivesAndBroadcasts proves a kick leases a queued
// invocation, settles it, and wakes a waiter, all before the recovery sweep would
// tick. This is the ≤4s ingress path: claim, kick, await.
func TestInvocationRunnerKickDrivesAndBroadcasts(t *testing.T) {
	s := testStore(t)
	clearInvocations(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv, _, err := s.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: op.ID, OrgID: orgID, Mode: "test", ProviderToolCallID: "tc-1",
		ActionName: "email.search", Params: []byte(`{}`), ParamsDigest: "d1",
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}

	settler := &fakeSettler{store: s, target: inv.ID}
	r := startRunner(t, s, settler)

	done, deregister := r.Await(ctx, inv.ID)
	defer deregister()
	r.Kick()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("waiter did not wake within the ingress budget")
	}

	got, err := s.GetOperationInvocation(ctx, inv.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationCompleted {
		t.Fatalf("status = %q, want completed", got.Status)
	}
	if atomic.LoadInt64(&settler.calls) != 1 {
		t.Fatalf("settle calls = %d, want 1", settler.calls)
	}
}

// TestInvocationRunnerAwaitAlreadyTerminal proves Await closes at once for an
// invocation that settled before the waiter registered, so a settle that raced the
// ingress is never missed.
func TestInvocationRunnerAwaitAlreadyTerminal(t *testing.T) {
	s := testStore(t)
	clearInvocations(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv, _, err := s.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: op.ID, OrgID: orgID, Mode: "test", ProviderToolCallID: "tc-1",
		ActionName: "email.search", Params: []byte(`{}`), ParamsDigest: "d1",
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}
	// Settle it terminally before any waiter registers.
	if _, err := s.FailOperationInvocation(ctx, inv.ID, storage.InvocationDenied, "out_of_bounds", time.Now().UTC()); err != nil {
		t.Fatalf("fail invocation: %v", err)
	}

	r := startRunner(t, s, &fakeSettler{store: s})
	done, deregister := r.Await(ctx, inv.ID)
	defer deregister()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("await did not close for an already-terminal invocation")
	}
}

// TestInvocationRunnerLeasesOncePerInvocation proves two kicks racing the same
// queued invocation settle it once, not twice: the lease and the in-work guard keep
// one execution owner.
func TestInvocationRunnerLeasesOncePerInvocation(t *testing.T) {
	s := testStore(t)
	clearInvocations(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv, _, err := s.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: op.ID, OrgID: orgID, Mode: "test", ProviderToolCallID: "tc-1",
		ActionName: "email.search", Params: []byte(`{}`), ParamsDigest: "d1",
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}

	settler := &fakeSettler{store: s, target: inv.ID}
	r := startRunner(t, s, settler)
	done, deregister := r.Await(ctx, inv.ID)
	defer deregister()
	r.Kick()
	r.Kick()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("waiter did not wake")
	}
	// Give any second, wrongly-leased drive a moment to run before asserting.
	time.Sleep(200 * time.Millisecond)
	if calls := atomic.LoadInt64(&settler.calls); calls != 1 {
		t.Fatalf("settle calls = %d, want exactly 1", calls)
	}
}
