package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// blockingGuard is a minimal leak boundary for the wiring tests: it blocks any
// payload carrying the canary marker and admits everything else. The concrete
// guard's detection is tested in the protectedstore package; here we only prove
// each durable sink calls the boundary and aborts the write when it fires.
type blockingGuard struct{}

func (blockingGuard) CheckDurable(_ context.Context, _ string, payload []byte) error {
	if bytes.Contains(payload, []byte("SHADWAY_CANARY_")) {
		return errors.New("blocked a canary")
	}
	return nil
}
func (blockingGuard) CheckModelRequest(context.Context, []string) error    { return nil }
func (blockingGuard) CheckModelCompletion(context.Context, []string) error { return nil }

// TestGuardBlocksLedgerLeak proves the ledger sink refuses to persist an entry
// whose payload carries a protected value, and that a clean entry still records.
func TestGuardBlocksLedgerLeak(t *testing.T) {
	s := testStore(t)
	s.UseGuard(blockingGuard{})
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	rec := NewRecorder(s, fixedClock{t: time.Now().UTC()})

	leaky := evt(ids.New("ev"), 0)
	leaky.Action.Params = map[string]any{"value": "SHADWAY_CANARY_ledger"}
	if err := rec.Record(ctx, taskID, leaky); err == nil {
		t.Fatal("ledger recorded a leaking entry; want the guard to block it")
	}
	entries, err := s.ListLedgerByTask(ctx, taskID)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("a blocked write still persisted %d entries", len(entries))
	}
	// A clean entry is unaffected by the boundary.
	if err := rec.Record(ctx, taskID, evt(ids.New("ev"), 0)); err != nil {
		t.Fatalf("clean entry blocked: %v", err)
	}
}

// TestGuardBlocksStateLeak proves the agent-state sink refuses a checkpoint that
// carries a protected value, and leaves the prior (zero) state intact.
func TestGuardBlocksStateLeak(t *testing.T) {
	s := testStore(t)
	s.UseGuard(blockingGuard{})
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	leaky := agent.State{Status: agent.StatusRunning, Outcome: "leaked SHADWAY_CANARY_state"}
	if err := s.SaveState(ctx, taskID, leaky); err == nil {
		t.Fatal("SaveState persisted a leaking checkpoint; want the guard to block it")
	}
	st, err := s.LoadState(ctx, taskID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Status != "" {
		t.Fatalf("a blocked SaveState still changed state: %+v", st)
	}
	// A clean checkpoint saves normally.
	if err := s.SaveState(ctx, taskID, agent.State{Status: agent.StatusRunning, Outcome: "in progress"}); err != nil {
		t.Fatalf("clean state blocked: %v", err)
	}
}
