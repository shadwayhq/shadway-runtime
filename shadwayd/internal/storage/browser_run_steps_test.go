package storage

import (
	"context"
	"errors"
	"testing"
)

// TestBrowserRunStepClaimDerivesBudget proves the step index is derived from
// the run's counter in the same transaction that advances it: every claim —
// regardless of how its act later fares — consumes exactly one step.
func TestBrowserRunStepClaimDerivesBudget(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID, MaxSteps: 40,
	}); err != nil {
		t.Fatal(err)
	}
	token := leaseOne(t, s, opID)
	if _, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunRunning}); err != nil {
		t.Fatal(err)
	}

	first, err := s.ClaimBrowserRunStep(ctx, opID, token, NewBrowserRunStep{
		ActionKind: "click", ActionParams: []byte(`{"x":10,"y":20}`), URLBefore: "https://a.example",
	})
	if err != nil || first.StepIndex != 0 || first.Status != BrowserStepClaimed {
		t.Fatalf("first step = %+v, %v", first, err)
	}
	second, err := s.ClaimBrowserRunStep(ctx, opID, token, NewBrowserRunStep{ActionKind: "scroll"})
	if err != nil || second.StepIndex != 1 {
		t.Fatalf("second step = %+v, %v", second, err)
	}
	run, err := s.GetBrowserRun(ctx, opID)
	if err != nil || run.StepsTaken != 2 {
		t.Fatalf("steps taken = %d, %v; want 2", run.StepsTaken, err)
	}

	if _, err := s.ClaimBrowserRunStep(ctx, opID, "stale", NewBrowserRunStep{ActionKind: "click"}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim with wrong token = %v, want ErrLeaseLost", err)
	}
	if _, err := s.ClaimBrowserRunStep(ctx, opID, "", NewBrowserRunStep{ActionKind: "click"}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("claim with empty token = %v, want ErrLeaseLost", err)
	}
}

// TestBrowserRunStepSettleAndReconcile proves the settle path records verdicts
// and the unresolved lookup drives takeover reconciliation: an indeterminate
// step stays visible until a verdict resolves it, and a settled run accepts no
// further claims.
func TestBrowserRunStepSettleAndReconcile(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, taskID, opID := seedBrowserRun(t, s)
	if _, _, err := s.ClaimBrowserRun(ctx, NewBrowserRun{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
	}); err != nil {
		t.Fatal(err)
	}
	token := leaseOne(t, s, opID)
	if _, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunRunning}); err != nil {
		t.Fatal(err)
	}
	step, err := s.ClaimBrowserRunStep(ctx, opID, token, NewBrowserRunStep{ActionKind: "click"})
	if err != nil {
		t.Fatal(err)
	}

	// The act timed out: the step goes indeterminate and stays the run's
	// unresolved frontier.
	if _, err := s.SettleBrowserRunStep(ctx, opID, token, step.StepIndex, BrowserStepOutcome{
		Status: BrowserStepIndeterminate, Error: "act timeout",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.GetLastUnresolvedBrowserRunStep(ctx, opID)
	if err != nil || pending.StepIndex != step.StepIndex || pending.Status != BrowserStepIndeterminate {
		t.Fatalf("unresolved = %+v, %v", pending, err)
	}

	// Reconciliation observed the click landed.
	resolved, err := s.SettleBrowserRunStep(ctx, opID, token, step.StepIndex, BrowserStepOutcome{
		Status: BrowserStepResolved, Resolution: BrowserStepApplied, URLAfter: "https://a.example/next",
	})
	if err != nil || resolved.Resolution != BrowserStepApplied || resolved.ResolvedAt == nil {
		t.Fatalf("resolved = %+v, %v", resolved, err)
	}
	if _, err := s.GetLastUnresolvedBrowserRunStep(ctx, opID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unresolved after verdict = %v, want ErrNotFound", err)
	}

	steps, err := s.ListBrowserRunSteps(ctx, opID)
	if err != nil || len(steps) != 1 {
		t.Fatalf("list = %v, %v", steps, err)
	}

	// A settled run accepts no further claims.
	if _, err := s.AdvanceBrowserRun(ctx, opID, token, BrowserRunUpdate{Status: BrowserRunCompleted}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimBrowserRunStep(ctx, opID, token, NewBrowserRunStep{ActionKind: "click"}); err == nil {
		t.Fatal("claim on a settled run must be refused")
	}
}
