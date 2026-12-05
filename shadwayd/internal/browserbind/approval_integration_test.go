package browserbind

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// composerMandate is what the composer signs for a browser job: the capability
// is granted, no individual browser step is named.
func composerGuard() *operation.Guard {
	return operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run")}, testClock{now: time.Now().UTC()})
}

// awaitPendingNeed waits for the operation to open an approval need.
func awaitPendingNeed(t *testing.T, store *storage.Store, opID string) storage.OperationNeed {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		needs, err := store.ListPendingOperationNeeds(context.Background(), opID)
		if err == nil && len(needs) > 0 {
			return needs[0]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no approval need was opened")
	return storage.OperationNeed{}
}

func answer(t *testing.T, store *storage.Store, need storage.OperationNeed, approve bool) {
	t.Helper()
	if err := operation.NewService(store).AnswerNeed(context.Background(), need.ID, operation.NeedAnswer{
		Approve: approve, ActionDigest: need.ActionDigest,
	}); err != nil {
		t.Fatal(err)
	}
}

func startRunner(t *testing.T, f *pageFixture) {
	t.Helper()
	f.runner.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.runner.Stop(ctx)
	})
}

func awaitStatus(t *testing.T, store *storage.Store, opID string, terminal bool) storage.Operation {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var op storage.Operation
	for time.Now().Before(deadline) {
		op, _ = store.GetOperation(context.Background(), opID)
		if storage.OperationTerminal(op.Status) == terminal && (terminal || op.Status == storage.OpWaitingApproval) {
			return op
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("operation %s ended in %s", opID, op.Status)
	return op
}

func TestApprovalHoldsTheBrowserAndDispatchesTheApprovedClick(t *testing.T) {
	pages := newFakePages(placeOrder)
	f := newPageFixture(t, pages, composerGuard(),
		click("e5", "button", "Place order"),
		toolCall("done", map[string]any{"summary": "ordered"}),
	)
	_, opID := f.placeSteps(t, 10)
	startRunner(t, f)

	need := awaitPendingNeed(t, f.store, opID)
	if !strings.Contains(need.Question, `button "Place order"`) || !strings.Contains(need.Question, "purchase or payment") {
		t.Fatalf("question = %q", need.Question)
	}
	var detail approvalFields
	if err := json.Unmarshal(need.Fields, &detail); err != nil || need.ActionDigest == "" ||
		detail.Class != "financial" || detail.Element != "Place order" || detail.Role != "button" {
		t.Fatalf("need detail = %+v (digest %q, err %v)", detail, need.ActionDigest, err)
	}
	if acts := pages.pageActs(); len(acts) != 0 {
		t.Fatalf("the click ran before approval: %+v", acts)
	}
	// The run is holding its browser: the session is still live.
	if f.sessions.released() {
		t.Fatal("the browser was released while waiting")
	}

	answer(t, f.store, need, true)
	op := awaitStatus(t, f.store, opID, true)
	if op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	acts := pages.pageActs()
	if len(acts) != 1 || acts[0].Kind != browser.RefClick || acts[0].Expect.Name != "Place order" {
		t.Fatalf("acts = %+v, want exactly the approved click", acts)
	}
}

func TestDeclineTellsTheModelAndTheRunContinues(t *testing.T) {
	pages := newFakePages(placeOrder)
	f := newPageFixture(t, pages, composerGuard(),
		click("e5", "button", "Place order"),
		toolCall("done", map[string]any{"summary": "stopped before ordering"}),
	)
	_, opID := f.placeSteps(t, 10)
	startRunner(t, f)

	answer(t, f.store, awaitPendingNeed(t, f.store, opID), false)
	op := awaitStatus(t, f.store, opID, true)
	if op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed: a decline is not a failure", op.Status, op.ErrorCode)
	}
	if acts := pages.pageActs(); len(acts) != 0 {
		t.Fatalf("a declined click ran: %+v", acts)
	}
	f.model.mu.Lock()
	defer f.model.mu.Unlock()
	last := f.model.reqs[len(f.model.reqs)-1].Messages[0].Parts[0].Text
	if !strings.Contains(last, "declined") {
		t.Fatalf("the model was not told about the decline:\n%s", last)
	}
}

func TestReversibleWritesProceedUnderTheBrowserGrant(t *testing.T) {
	save := browser.ElementInfo{Ref: "e7", Role: "button", Name: "Save changes", Visible: true}
	pages := newFakePages(save)
	f := newPageFixture(t, pages, composerGuard(),
		click("e7", "button", "Save changes"),
		toolCall("done", map[string]any{"summary": "saved"}),
	)
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted || len(pages.pageActs()) != 1 {
		t.Fatalf("operation = %s/%s acts %d, want the save to proceed without asking", op.Status, op.ErrorCode, len(pages.pageActs()))
	}
}

func TestApprovalAfterTheBrowserWasReleasedReplaysTheSameClick(t *testing.T) {
	pages := newFakePages(placeOrder)
	f := newPageFixture(t, pages, composerGuard(),
		click("e5", "button", "Place order"),
		toolCall("done", map[string]any{"summary": "ordered"}),
	)
	// Two minutes of session time leaves nothing to hold with, so the run
	// parks at once and lets the browser go.
	_, opID := f.placeStepsMinutes(t, 10, 2)
	startRunner(t, f)

	need := awaitPendingNeed(t, f.store, opID)
	awaitStatus(t, f.store, opID, false)
	deadline := time.Now().Add(3 * time.Second)
	for !f.sessions.released() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !f.sessions.released() {
		t.Fatal("the parked run kept its browser")
	}

	answer(t, f.store, need, true)
	op := awaitStatus(t, f.store, opID, true)
	if op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	var clicked bool
	for _, a := range pages.pageActs() {
		if a.Kind == browser.RefClick && a.Expect.Name == "Place order" && a.Ref == "e5" {
			clicked = true
		}
	}
	if !clicked {
		t.Fatalf("acts = %+v, want the approved click replayed on the re-found element", pages.pageActs())
	}
}
