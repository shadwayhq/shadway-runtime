package recipebind

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// stubChecker answers first-use connection checks and counts them.
type stubChecker struct {
	mu    sync.Mutex
	ok    bool
	calls int
}

func (c *stubChecker) CheckConnection(context.Context, string, string, string) (bool, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if !c.ok {
		return false, "The connection is missing permissions. Reconnect and approve: Edit your spreadsheets.", nil
	}
	return true, "", nil
}

func (c *stubChecker) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func checkedHarness(t *testing.T, ok bool) (*harness, *stubChecker, string) {
	t.Helper()
	h, _ := newHarness(t, orderAction, orderGraph())
	checker := &stubChecker{ok: ok}
	h.checker = checker
	h.rebuild()
	rev, err := h.store.PinnedRecipeRevision(context.Background(), h.task, orderAction)
	if err != nil {
		t.Fatal(err)
	}
	return h, checker, rev.Revision.ID
}

func TestFirstUseChecksRunOncePerRevision(t *testing.T) {
	h, checker, revID := checkedHarness(t, true)
	for wake := range 2 {
		opID := h.place(orderAction, map[string]any{"po": "PO-1", "amount": 1.0}, wake)
		if err := h.drive(context.Background(), opID); err != nil {
			t.Fatal(err)
		}
		if op := h.op(opID); op.Status != storage.OpCompleted {
			t.Fatalf("firing %d status = %s (%s)", wake, op.Status, op.ProgressSummary)
		}
	}
	// orderGraph uses two apps: one check each, for the first firing only.
	if checker.count() != 2 {
		t.Fatalf("checks = %d, want 2 (one per app, first firing only)", checker.count())
	}
	if c, err := h.store.RevisionCheck(context.Background(), revID); err != nil || c.Status != storage.CheckPassed {
		t.Fatalf("check = %+v, %v", c, err)
	}
}

func TestFirstUseWaitsForAnotherFiringsCheck(t *testing.T) {
	h, checker, revID := checkedHarness(t, true)
	ctx := context.Background()
	if _, claimed, err := h.store.ClaimRevisionCheck(ctx, revID, h.orgID, "test", "op_elsewhere", h.clock, h.clock.Add(checkLease)); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	opID := h.place(orderAction, map[string]any{"po": "PO-1", "amount": 1.0}, 0)
	if err := h.drive(ctx, opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpRunning || h.reg.totalWrites() != 0 || checker.count() != 0 {
		t.Fatalf("status = %s, writes = %d, checks = %d; want it waiting with nothing written", op.Status, h.reg.totalWrites(), checker.count())
	}
	// The other holder died: once its lease runs out this firing takes over.
	h.advance(checkLease + time.Second)
	if err := h.drive(ctx, opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpCompleted || checker.count() != 2 {
		t.Fatalf("status = %s (%s), checks = %d", op.Status, op.ProgressSummary, checker.count())
	}
}

func TestFailedFirstUseCheckBlocksWrites(t *testing.T) {
	h, checker, revID := checkedHarness(t, false)
	ctx := context.Background()
	first := h.place(orderAction, map[string]any{"po": "PO-1", "amount": 1.0}, 0)
	if err := h.drive(ctx, first); err != nil {
		t.Fatal(err)
	}
	op := h.op(first)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) || h.reg.totalWrites() != 0 {
		t.Fatalf("status = %s (%s) %q, writes = %d", op.Status, op.ErrorCode, op.ProgressSummary, h.reg.totalWrites())
	}
	// A second job within the retry window fails fast on the recorded result.
	second := h.place(orderAction, map[string]any{"po": "PO-2", "amount": 1.0}, 1)
	if err := h.drive(ctx, second); err != nil {
		t.Fatal(err)
	}
	if op := h.op(second); op.Status != storage.OpFailed || checker.count() != 1 {
		t.Fatalf("second status = %s, checks = %d; want failed on the recorded check", op.Status, checker.count())
	}
	// After the app is reconnected and the retry window passes, it checks again.
	checker.mu.Lock()
	checker.ok = true
	checker.mu.Unlock()
	h.advance(checkRetry + time.Second)
	third := h.place(orderAction, map[string]any{"po": "PO-3", "amount": 1.0}, 2)
	if err := h.drive(ctx, third); err != nil {
		t.Fatal(err)
	}
	if op := h.op(third); op.Status != storage.OpCompleted {
		t.Fatalf("third status = %s (%s)", op.Status, op.ProgressSummary)
	}
	if c, _ := h.store.RevisionCheck(ctx, revID); c.Status != storage.CheckPassed {
		t.Fatalf("check = %+v, want passed", c)
	}
}

func TestStaleCheckHolderCannotOverwrite(t *testing.T) {
	h, _, revID := checkedHarness(t, true)
	ctx := context.Background()
	if _, claimed, _ := h.store.ClaimRevisionCheck(ctx, revID, h.orgID, "test", "op_slow", h.clock, h.clock.Add(time.Second)); !claimed {
		t.Fatal("first claim refused")
	}
	later := h.clock.Add(time.Minute)
	if _, claimed, _ := h.store.ClaimRevisionCheck(ctx, revID, h.orgID, "test", "op_fast", later, later.Add(checkLease)); !claimed {
		t.Fatal("takeover after the lease was refused")
	}
	if _, err := h.store.FinishRevisionCheck(ctx, revID, "op_slow", later, storage.RevisionCheckOutcome{Passed: true}); err != storage.ErrNotFound {
		t.Fatalf("stale finish = %v, want ErrNotFound", err)
	}
}
