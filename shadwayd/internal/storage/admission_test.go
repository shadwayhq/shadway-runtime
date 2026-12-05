package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// uniqueScope gives each test its own scope so runs against the persistent dev
// database never collide on leftover rate, capacity, or lease rows.
func uniqueScope() admission.Scope {
	return admission.Scope{Kind: admission.ScopeOrg, ID: ids.New("scp")}
}

// The strict semaphore is the correctness centerpiece: with a cap of one and
// many concurrent acquirers, exactly one must win. This is the case the browser
// count-under-cap query gets wrong, so it runs concurrently (under -race in CI).
func TestAcquireLeaseStrictSemaphore(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	expires := time.Now().UTC().Add(time.Minute)

	const workers = 32
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		granted int
	)
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		holder := "op_" + string(rune('a'+i))
		go func() {
			defer wg.Done()
			_, ok, err := s.AcquireLease(ctx, "rule_cap", scope, holder, admission.LeaseWorkflow, 1, expires)
			if err != nil {
				t.Errorf("acquire: %v", err)
				return
			}
			if ok {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if granted != 1 {
		t.Fatalf("granted = %d leases against a cap of 1, want exactly 1", granted)
	}
}

// A holder re-acquiring the same scope gets its existing lease back without a
// second charge, so a DBOS replay never double-counts occupancy.
func TestAcquireLeaseIdempotentForHolder(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	expires := time.Now().UTC().Add(time.Minute)

	first, ok, err := s.AcquireLease(ctx, "rule_cap", scope, "op_1", admission.LeaseSession, 1, expires)
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	// A second acquire by the same holder, still against a cap of one, must succeed
	// and return the same lease rather than defer at cap.
	second, ok, err := s.AcquireLease(ctx, "rule_cap", scope, "op_1", admission.LeaseSession, 1, expires)
	if err != nil || !ok {
		t.Fatalf("re-acquire: ok=%v err=%v", ok, err)
	}
	if second.ID != first.ID {
		t.Fatalf("re-acquire returned a new lease %s, want the existing %s", second.ID, first.ID)
	}
}

// Releasing a lease restores capacity so the next acquirer can take the slot, and
// the reaper does the same for a holder that died without releasing.
func TestReleaseAndReapRestoreCapacity(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()

	held, ok, err := s.AcquireLease(ctx, "rule_cap", scope, "op_1", admission.LeaseWorkflow, 1, time.Now().UTC().Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	// Full pool: the next holder defers.
	if _, ok, _ := s.AcquireLease(ctx, "rule_cap", scope, "op_2", admission.LeaseWorkflow, 1, time.Now().UTC().Add(time.Minute)); ok {
		t.Fatal("second acquire admitted against a full pool")
	}
	if err := s.ReleaseLease(ctx, held.ID); err != nil {
		t.Fatal(err)
	}
	// Capacity restored: the next holder is admitted.
	if _, ok, _ := s.AcquireLease(ctx, "rule_cap", scope, "op_2", admission.LeaseWorkflow, 1, time.Now().UTC().Add(time.Minute)); !ok {
		t.Fatal("acquire after release was refused; capacity not restored")
	}

	// A dead holder whose lease expired is reaped, restoring capacity again.
	deadExpiry := time.Now().UTC().Add(-time.Minute)
	if _, ok, err := s.AcquireLease(ctx, "rule_reap", scope, "op_dead", admission.LeaseRequest, 1, deadExpiry); err != nil || !ok {
		t.Fatalf("acquire dead holder: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := s.AcquireLease(ctx, "rule_reap", scope, "op_live", admission.LeaseRequest, 1, time.Now().UTC().Add(time.Minute)); ok {
		t.Fatal("acquired against a pool the dead holder still occupies before reaping")
	}
	// The reaper is global, so it may also clear leftover expired leases from an
	// earlier run against this persistent database. Assert it reaped at least our
	// dead holder; the capacity-restoration check below proves this scope was freed.
	reaped, err := s.ReapExpiredLeases(ctx, time.Now().UTC(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if reaped < 1 {
		t.Fatalf("reaped = %d, want at least 1", reaped)
	}
	if _, ok, _ := s.AcquireLease(ctx, "rule_reap", scope, "op_live", admission.LeaseRequest, 1, time.Now().UTC().Add(time.Minute)); !ok {
		t.Fatal("acquire after reap was refused; capacity not restored")
	}
}

// GCRA state deferral and rollover: once the burst is spent the next arrival
// defers with a retry time, and after the clock reaches it the same scope is
// admitted again. The stored arrival time makes this durable across calls.
func TestAdmitRateDeferThenRollover(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	// 2 per second, burst 2: two immediate arrivals, then defer.
	rate := admission.CompiledRate{Rate: 2, Period: time.Second, Burst: 2}
	now := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	for i := 0; i < 2; i++ {
		out, err := s.AdmitRate(ctx, "rule_rate", scope, rate, 1, now)
		if err != nil || !out.Admitted {
			t.Fatalf("burst arrival %d: admitted=%v err=%v", i, out.Admitted, err)
		}
	}
	out, err := s.AdmitRate(ctx, "rule_rate", scope, rate, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	if out.Admitted {
		t.Fatal("third arrival admitted; burst should be spent")
	}
	if out.RetryAt.IsZero() || !out.RetryAt.After(now) {
		t.Fatalf("retryAt = %v, want a future time", out.RetryAt)
	}

	// At the advertised retry time the same scope is admitted again.
	out, err = s.AdmitRate(ctx, "rule_rate", scope, rate, 1, out.RetryAt)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Admitted {
		t.Fatal("arrival at the advertised retry time was refused")
	}
}

// A reservation charges exactly once: the first call records it, a replay reports
// it was already charged and writes nothing.
func TestReserveIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()

	charged, err := s.Reserve(ctx, "op_1", "rule_rate", scope, 1)
	if err != nil || !charged {
		t.Fatalf("first reserve: charged=%v err=%v", charged, err)
	}
	charged, err = s.Reserve(ctx, "op_1", "rule_rate", scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if charged {
		t.Fatal("replay charged a second time; reservation not idempotent")
	}
	has, err := s.HasReservations(ctx, "op_1")
	if err != nil || !has {
		t.Fatalf("HasReservations: has=%v err=%v", has, err)
	}
}

// The wait registry parks a deferred operation, finds it again by scope so a
// freed resource can wake it, and clears it on resume.
func TestWaitRegistry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	w := admission.Wait{
		OperationID: "op_1", WorkflowID: "wf_1", OrgID: "org_acme", Mode: "test",
		Rule: "rule_cap", Scope: scope, Resource: "phone.call",
		RetryAt: time.Now().UTC().Add(time.Hour),
	}
	if err := s.ParkWait(ctx, w); err != nil {
		t.Fatal(err)
	}
	waiters, err := s.WaitersForScope(ctx, "rule_cap", scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiters) != 1 || waiters[0].WorkflowID != "wf_1" {
		t.Fatalf("waiters = %+v, want one for wf_1", waiters)
	}
	if err := s.ClearWait(ctx, "op_1"); err != nil {
		t.Fatal(err)
	}
	waiters, err = s.WaitersForScope(ctx, "rule_cap", scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(waiters) != 0 {
		t.Fatalf("waiters after clear = %+v, want none", waiters)
	}
}

func TestReaperPreservesLeaseRenewedAfterScan(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	scope := uniqueScope()
	cutoff := time.Now().UTC()
	lease, ok, err := s.AcquireLease(ctx, "renewal_race", scope, "holder", admission.LeaseWorkflow, 1, cutoff.Add(-time.Minute))
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	// The reaper has selected this expired identity. The holder renews before
	// the deletion transaction obtains the row lock.
	future := cutoff.Add(time.Hour)
	if err := s.HeartbeatLease(ctx, lease.ID, future); err != nil {
		t.Fatal(err)
	}
	if err := s.HeartbeatLease(ctx, lease.ID, cutoff.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	released, err := s.releaseExpiredLease(ctx, lease.ID, cutoff)
	if err != nil || released {
		t.Fatalf("renewed lease reaped: %v %v", released, err)
	}
	if _, ok, err := s.AcquireLease(ctx, "renewal_race", scope, "other", admission.LeaseWorkflow, 1, future); err != nil || ok {
		t.Fatalf("occupied capacity reused: %v %v", ok, err)
	}
	if err := s.ReleaseLease(ctx, lease.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.HeartbeatLease(ctx, lease.ID, future); !errors.Is(err, ErrAdmissionLeaseLost) {
		t.Fatalf("lost lease heartbeat: %v", err)
	}
	released, err = s.releaseExpiredLease(ctx, lease.ID, future.Add(time.Second))
	if err != nil || released {
		t.Fatalf("already released lease reaped again: %v %v", released, err)
	}
}
