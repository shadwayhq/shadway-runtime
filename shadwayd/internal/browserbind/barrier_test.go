package browserbind

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeMandates is an operation.MandateAuthorizer returning a fixed mandate, so the
// barrier tests run against a real guard evaluation without a mandate store.
type fakeMandates struct{ mandate shadway.Mandate }

func (f fakeMandates) Authorize(context.Context, string) (shadway.Mandate, gateway.State, error) {
	return f.mandate, gateway.State{}, nil
}

// browserMandate authorizes the named browser act classes with room under its
// limits, so an act denies only for a reason the guard itself produces.
func browserMandate(actions ...string) shadway.Mandate {
	rules := make([]shadway.Rule, 0, len(actions))
	for _, a := range actions {
		rules = append(rules, shadway.Rule{ID: "allow-" + a, Action: a})
	}
	return shadway.Mandate{
		Version: 1, ExpiresAt: time.Now().UTC().Add(24 * time.Hour), Allow: rules,
		Limits: shadway.Limits{MaxSpendMinor: 100_00, MaxActions: 50}, OnBoundary: shadway.BoundaryPause,
	}
}

// awaitTerminal drives the runner until the operation reaches a terminal status.
// start starts the fixture's runner once and stops it when the test ends.
func (f *opDriveFixture) start(t *testing.T) {
	t.Helper()
	f.started.Do(func() {
		f.runner.Start()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = f.runner.Stop(ctx)
		})
	})
}

func (f *opDriveFixture) awaitTerminal(t *testing.T, opID string) storage.Operation {
	t.Helper()
	f.start(t)
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, err := f.store.GetOperation(ctx, opID)
		if err == nil && storage.OperationTerminal(op.Status) {
			return op
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("operation %s did not settle", opID)
	return storage.Operation{}
}

// TestBarrierGatesConsequentialClick proves a click the classifier reads as
// financial never reaches the page on its own: the guard holds it for a
// person's approval, and nothing is dispatched while the run waits.
func TestBarrierGatesConsequentialClick(t *testing.T) {
	guard := operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run/financial")}, testClock{now: time.Now().UTC()})
	f := newGuardedOpDriveFixture(t, guard,
		toolCall("click", map[string]any{"x": 10, "y": 20}),
		toolCall("done", map[string]any{"summary": "unreached"}),
	)
	f.sessions.element = browser.ElementInfo{
		Role: "button", Name: "Place order", SubmitsForm: true, FormMethod: "post", InForm: true, Available: true,
	}
	_, opID := f.place(t)
	f.runner.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.runner.Stop(ctx)
	})

	deadline := time.Now().Add(5 * time.Second)
	var op storage.Operation
	for time.Now().Before(deadline) {
		op, _ = f.store.GetOperation(context.Background(), opID)
		if op.Status == storage.OpWaitingApproval {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if op.Status != storage.OpWaitingApproval {
		t.Fatalf("status=%q code=%q, want waiting_approval", op.Status, op.ErrorCode)
	}
	for _, k := range f.sessions.actKinds() {
		if k == browser.ActClick {
			t.Fatalf("a financial click reached the page before approval")
		}
	}
}

// TestBarrierAllowsFreeNavigation proves the barrier does not block a free act: a
// navigation click dispatches and the run completes even with the guard wired.
func TestBarrierAllowsFreeNavigation(t *testing.T) {
	guard := operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run/read_navigation")}, testClock{now: time.Now().UTC()})
	f := newGuardedOpDriveFixture(t, guard,
		toolCall("click", map[string]any{"x": 10, "y": 20}),
		toolCall("done", map[string]any{"summary": "opened the next page"}),
	)
	f.sessions.element = browser.ElementInfo{Role: "button", Name: "Next", SubmitsForm: false, Available: true}
	_, opID := f.place(t)

	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status=%q code=%q, want completed", op.Status, op.ErrorCode)
	}
	var clicked bool
	for _, k := range f.sessions.actKinds() {
		if k == browser.ActClick {
			clicked = true
		}
	}
	if !clicked {
		t.Fatalf("the navigation click did not dispatch, want it free")
	}
}
