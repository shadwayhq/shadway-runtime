package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// opClaim seeds an org, mandate, and task, then returns a claim template the
// per-test helpers fill in. Each test gets its own fixture chain so the shared
// test database needs no cross-test isolation.
func seedOperationFixture(t *testing.T, s *Store) (orgID, mandateID, taskID string) {
	t.Helper()
	orgID, mandateID = seedMandate(t, s)
	taskID = mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	return orgID, mandateID, taskID
}

func claimOperation(t *testing.T, s *Store, orgID, mandateID, taskID, key string, maxOpen int, maxSpend int64) (Operation, bool) {
	t.Helper()
	op, inserted, err := s.ClaimOperation(context.Background(), NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "browser.run", RunMode: "loop", Objective: "do a thing",
		MaxSpendMinor: maxSpend, MaxOpenPerMandate: maxOpen,
	})
	if err != nil {
		t.Fatalf("claim operation: %v", err)
	}
	return op, inserted
}

// leaseToken leases the operation for a loop driver and returns its fence token.
func leaseToken(t *testing.T, s *Store, id string) string {
	t.Helper()
	token := "lease-" + id
	now := time.Now()
	ops, err := s.LeaseOperations(context.Background(), token, now.Add(time.Minute), now, 0, 1000)
	if err != nil {
		t.Fatalf("lease: %v", err)
	}
	for _, o := range ops {
		if o.ID == id {
			return token
		}
	}
	t.Fatalf("lease did not claim %s", id)
	return ""
}

// TestOperationClaimReplay proves the two-phase claim inserts once and the open
// counter moves once: a replay under the same execution key returns the original
// row and creates nothing.
func TestOperationClaimReplay(t *testing.T) {
	s := testStore(t)
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	key := "exec:" + taskID + ":0:0"

	first, inserted := claimOperation(t, s, orgID, mandateID, taskID, key, 8, 0)
	if !inserted {
		t.Fatal("first claim did not insert")
	}
	second, inserted := claimOperation(t, s, orgID, mandateID, taskID, key, 8, 0)
	if inserted {
		t.Fatal("replay inserted a second row")
	}
	if first.ID != second.ID {
		t.Fatalf("replay returned a different id: %s vs %s", first.ID, second.ID)
	}
	usage, err := s.GetMandateUsage(context.Background(), mandateID)
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.OpenOperations != 1 {
		t.Fatalf("open operations = %d, want 1 after a claim and a replay", usage.OpenOperations)
	}
}

// TestOperationTransitionGraph proves legal transitions apply, an illegal jump is
// rejected before any write, and a legitimate cycle is allowed.
func TestOperationTransitionGraph(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	token := leaseToken(t, s, op.ID)
	fence := OpFence{Token: token}

	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpCompleted}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("queued -> completed = %v, want ErrIllegalTransition", err)
	}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("queued -> running: %v", err)
	}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpWaitingInput}); err != nil {
		t.Fatalf("running -> waiting_input: %v", err)
	}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("waiting_input -> running (the cycle): %v", err)
	}
}

// TestOperationFence proves a mutation with the wrong token is rejected as a lost
// lease and never writes, while the holder's token succeeds and bumps the version.
func TestOperationFence(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	token := leaseToken(t, s, op.ID)

	if _, err := s.AdvanceOperation(ctx, op.ID, OpFence{Token: "wrong"}, OpAdvance{Status: OpRunning}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("wrong token = %v, want ErrLeaseLost", err)
	}
	if err := s.RenewOperationLease(ctx, op.ID, "wrong", time.Now().Add(time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("renew wrong token = %v, want ErrLeaseLost", err)
	}
	updated, err := s.AdvanceOperation(ctx, op.ID, OpFence{Token: token}, OpAdvance{Status: OpRunning})
	if err != nil {
		t.Fatalf("holder advance: %v", err)
	}
	if updated.StateVersion != op.StateVersion+1 {
		t.Fatalf("state version = %d, want %d", updated.StateVersion, op.StateVersion+1)
	}
}

// TestEffectSpendAccounting proves the reservation lifecycle: a spend-bearing
// claim reserves, an applied settle commits, a not_applied settle releases, and
// an unknown settle keeps the reservation.
func TestEffectSpendAccounting(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 1000)
	token := leaseToken(t, s, op.ID)
	fence := OpFence{Token: token}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("to running: %v", err)
	}

	cases := []struct {
		name          string
		resolution    string
		wantReserved  int64
		wantCommitted int64
	}{
		{"applied commits", ResolutionApplied, 0, 100},
		{"not_applied releases", ResolutionNotApplied, 0, 0},
		{"unknown keeps reservation", ResolutionUnknown, 100, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opN, eff, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{
				Kind: "purchase", AmountMinor: 100, Status: EffectAuthorized,
			})
			if err != nil || !ok {
				t.Fatalf("claim effect: ok=%v err=%v", ok, err)
			}
			if opN.SpendReservedMinor < 100 {
				t.Fatalf("reserved after claim = %d, want at least 100", opN.SpendReservedMinor)
			}
			if _, err := s.MarkOperationEffectDispatching(ctx, op.ID, fence, eff.EffectIndex, time.Now()); err != nil {
				t.Fatalf("dispatching: %v", err)
			}
			if _, _, err := s.SettleOperationEffect(ctx, op.ID, fence, EffectSettle{
				EffectIndex: eff.EffectIndex, Status: EffectExecuted, MarkExecuted: true,
			}); err != nil {
				t.Fatalf("executed: %v", err)
			}
			usageBefore, _ := s.GetMandateUsage(ctx, mandateID)
			if _, _, err := s.SettleOperationEffect(ctx, op.ID, fence, EffectSettle{
				EffectIndex: eff.EffectIndex, Status: EffectResolved, Resolution: tc.resolution,
			}); err != nil {
				t.Fatalf("resolve: %v", err)
			}
			usage, _ := s.GetMandateUsage(ctx, mandateID)
			deltaReserved := usage.ReservedMinor - (usageBefore.ReservedMinor - 100)
			deltaCommitted := usage.CommittedMinor - usageBefore.CommittedMinor
			if deltaReserved != tc.wantReserved {
				t.Fatalf("reserved change = %d, want %d", deltaReserved, tc.wantReserved)
			}
			if deltaCommitted != tc.wantCommitted {
				t.Fatalf("committed change = %d, want %d", deltaCommitted, tc.wantCommitted)
			}
		})
	}
}

// TestConcurrentSpendReservation proves the mandate-wide cap holds under
// concurrency: two effects each reserving 80 against a 100 cap, exactly one wins.
func TestConcurrentSpendReservation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 100)
	token := leaseToken(t, s, op.ID)
	fence := OpFence{Token: token}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("to running: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, ok, err := s.ClaimOperationEffect(ctx, op.ID, fence, EffectClaim{
				Kind: "purchase", AmountMinor: 80, Status: EffectAuthorized,
			})
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
			}
			results[i] = ok
		}(i)
	}
	wg.Wait()

	won := 0
	for _, ok := range results {
		if ok {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("winners = %d, want exactly 1 ($80 + $80 must not both fit in $100)", won)
	}
}

// TestConcurrentOpenOperationCap proves the fan-out cap holds under concurrency:
// with a cap of 2 and 5 concurrent claims, exactly 2 operations are placed.
func TestConcurrentOpenOperationCap(t *testing.T) {
	s := testStore(t)
	orgID, mandateID, taskID := seedOperationFixture(t, s)

	const openCap, attempts = 2, 5
	var wg sync.WaitGroup
	placed := make([]bool, attempts)
	for i := range attempts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := s.ClaimOperation(context.Background(), NewOperation{
				ExecutionKey: fmt.Sprintf("exec:%s:%d:0", taskID, i), OrgID: orgID, Mode: "test",
				TaskID: taskID, MandateID: mandateID, Kind: "browser.run", RunMode: "loop",
				MaxOpenPerMandate: openCap,
			})
			switch {
			case err == nil:
				placed[i] = true
			case errors.Is(err, ErrOperationLimit):
				placed[i] = false
			default:
				t.Errorf("claim %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	got := 0
	for _, ok := range placed {
		if ok {
			got++
		}
	}
	if got != openCap {
		t.Fatalf("placed = %d, want exactly %d (the cap)", got, openCap)
	}
	usage, _ := s.GetMandateUsage(context.Background(), mandateID)
	if usage.OpenOperations != openCap {
		t.Fatalf("open operations counter = %d, want %d", usage.OpenOperations, openCap)
	}
}

// TestUndeliveredWakeSweep proves a settled operation records a parent wake the
// delivery sweep can find once, then stamp so it is not re-delivered.
func TestUndeliveredWakeSweep(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	op, _ := claimOperation(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", 8, 0)
	token := leaseToken(t, s, op.ID)
	fence := OpFence{Token: token}
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{Status: OpRunning}); err != nil {
		t.Fatalf("to running: %v", err)
	}
	fin := time.Now().UTC()
	if _, err := s.AdvanceOperation(ctx, op.ID, fence, OpAdvance{
		Status: OpCompleted, FinishedAt: &fin, ReleaseLease: true,
		Events: []OpEventWrite{{Kind: "operation.completed", ParentWake: true, Data: []byte(`{"status":"completed"}`)}},
	}); err != nil {
		t.Fatalf("settle: %v", err)
	}

	wakes, err := s.ListUndeliveredWakes(ctx, 100)
	if err != nil {
		t.Fatalf("list wakes: %v", err)
	}
	found := -1
	for i, w := range wakes {
		if w.OperationID == op.ID {
			found = i
		}
	}
	if found < 0 {
		t.Fatal("settled operation has no undelivered wake")
	}
	if wakes[found].TaskID != taskID {
		t.Fatalf("wake task = %q, want %q", wakes[found].TaskID, taskID)
	}
	if err := s.MarkOperationWakeDelivered(ctx, op.ID, wakes[found].Seq); err != nil {
		t.Fatalf("mark delivered: %v", err)
	}
	after, _ := s.ListUndeliveredWakes(ctx, 100)
	for _, w := range after {
		if w.OperationID == op.ID {
			t.Fatal("wake still undelivered after stamping")
		}
	}
}

// claimQueued claims n queued loop operations for one fresh tenant and returns
// the tenant's org id and the claimed ids.
func claimQueued(t *testing.T, s *Store, n int) (string, map[string]bool) {
	t.Helper()
	orgID, mandateID, taskID := seedOperationFixture(t, s)
	ids := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		op, _ := claimOperation(t, s, orgID, mandateID, taskID, fmt.Sprintf("exec:%s:%d:0", taskID, i), 1000, 0)
		ids[op.ID] = true
	}
	return orgID, ids
}

// countIn counts the leased operations that belong to ids.
func countIn(ops []Operation, ids map[string]bool) int {
	n := 0
	for _, o := range ops {
		if ids[o.ID] {
			n++
		}
	}
	return n
}

// TestLeaseOperationsOrgCap proves the per-org cap bounds a tenant within a
// single sweep, counts work already in flight (running, and queued rows another
// sweep has just leased), and leaves other tenants' headroom untouched. The
// shared test database holds other tests' rows, so every assertion counts only
// this test's tenants and the sweep limit is large enough to reach them all.
func TestLeaseOperationsOrgCap(t *testing.T) {
	const (
		orgCap   = 3
		allBatch = 100_000
	)
	cases := []struct {
		name          string
		queued        int
		running       int
		wantFirst     int
		wantImmediate int
	}{
		{name: "backlog larger than cap", queued: 10, wantFirst: orgCap},
		{name: "backlog smaller than cap", queued: 2, wantFirst: 2},
		{name: "running work consumes headroom", queued: 5, running: 2, wantFirst: 1},
		{name: "already at cap", queued: 4, running: orgCap, wantFirst: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			ctx := context.Background()
			_, queued := claimQueued(t, s, tc.queued+tc.running)
			_, otherQueued := claimQueued(t, s, 2)

			// Promote tc.running rows to running under one fence, and heartbeat
			// them far ahead so the capped sweep does not treat them as stalled.
			now := time.Now()
			if _, err := s.LeaseOperations(ctx, "promote", now.Add(time.Minute), now, 0, 100_000); err != nil {
				t.Fatal(err)
			}
			promoted := 0
			for id := range queued {
				if promoted == tc.running {
					break
				}
				if _, err := s.AdvanceOperation(ctx, id, OpFence{Token: "promote"}, OpAdvance{Status: OpRunning}); err != nil {
					t.Fatalf("promote %s: %v", id, err)
				}
				if err := s.RenewOperationLease(ctx, id, "promote", now.Add(time.Hour)); err != nil {
					t.Fatalf("renew %s: %v", id, err)
				}
				delete(queued, id)
				promoted++
			}

			// Every other test row leased above expires within a minute; sweep
			// past that so the queued rows are all eligible again.
			at := time.Now().Add(2 * time.Minute)
			first, err := s.LeaseOperations(ctx, "cap-first", at.Add(time.Minute), at, orgCap, allBatch)
			if err != nil {
				t.Fatal(err)
			}
			if got := countIn(first, queued); got != tc.wantFirst {
				t.Fatalf("first sweep claimed %d of the tenant's queued rows, want %d", got, tc.wantFirst)
			}
			if got := countIn(first, otherQueued); got != 2 {
				t.Fatalf("first sweep claimed %d of the other tenant's rows, want 2", got)
			}

			// A second sweep at the same instant sees the first sweep's leased rows
			// as in flight and takes nothing more for the tenant.
			second, err := s.LeaseOperations(ctx, "cap-second", at.Add(time.Minute), at, orgCap, allBatch)
			if err != nil {
				t.Fatal(err)
			}
			if got := countIn(second, queued); got != tc.wantImmediate {
				t.Fatalf("second sweep claimed %d more of the tenant's rows, want %d", got, tc.wantImmediate)
			}
		})
	}
}

// TestLeaseOperationsOrgCapConcurrent proves concurrent sweeps from several
// workers cannot together claim past the cap: the capped claim is serialized.
func TestLeaseOperationsOrgCapConcurrent(t *testing.T) {
	const (
		orgCap  = 4
		workers = 8
	)
	s := testStore(t)
	ctx := context.Background()
	_, queued := claimQueued(t, s, 20)

	at := time.Now().Add(2 * time.Minute)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed int
		errs    []error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ops, err := s.LeaseOperations(ctx, fmt.Sprintf("worker-%d", w), at.Add(time.Minute), at, orgCap, 100_000)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			claimed += countIn(ops, queued)
		}(w)
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("sweep errors: %v", errs)
	}
	if claimed != orgCap {
		t.Fatalf("concurrent sweeps claimed %d of the tenant's rows, want exactly %d", claimed, orgCap)
	}
}
