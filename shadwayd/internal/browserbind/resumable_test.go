package browserbind

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// awaitStatus drives the runner until the operation reaches a target status.
func (f *opDriveFixture) awaitStatus(t *testing.T, opID, want string) storage.Operation {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, err := f.store.GetOperation(ctx, opID)
		if err == nil && op.Status == want {
			return op
		}
		time.Sleep(20 * time.Millisecond)
	}
	op, _ := f.store.GetOperation(ctx, opID)
	t.Fatalf("operation %s did not reach %q (last %q)", opID, want, op.Status)
	return storage.Operation{}
}

// TestResumableInputReopensSession proves an input wait is resumable: the run takes
// a step, requests input, parks and releases its session, and after the parent
// answers the need the runner reopens a fresh session, returns to the checkpointed
// page, and drives the run to completion.
func TestResumableInputReopensSession(t *testing.T) {
	f := newOpDriveFixture(t,
		toolCall("click", map[string]any{"x": 10, "y": 20}),
		toolCall("request_input", map[string]any{"prompt": "log in on your device, then continue"}),
		toolCall("done", map[string]any{"summary": "order confirmed after sign-in"}),
	)
	_, opID := f.place(t)

	f.runner.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.runner.Stop(ctx)
	})

	// The run parks on an input need and drops its session.
	f.awaitStatus(t, opID, storage.OpWaitingInput)
	needs, err := f.store.ListPendingOperationNeeds(context.Background(), opID)
	if err != nil || len(needs) != 1 || needs[0].Kind != storage.NeedInput {
		t.Fatalf("pending needs = %v err=%v, want one input need", needs, err)
	}
	if !f.sessions.released() {
		t.Fatalf("session still held while waiting for input, want it released")
	}

	// The parent answers; the runner re-leases the now-running operation, reopens a
	// session from the checkpoint, and completes.
	svc := operation.NewService(f.store, operation.WithClock(testClock{now: time.Now().UTC()}))
	if err := svc.AnswerNeed(context.Background(), needs[0].ID, operation.NeedAnswer{Approve: true, ActionDigest: needs[0].ActionDigest}); err != nil {
		t.Fatalf("answer need: %v", err)
	}

	op := f.awaitStatus(t, opID, storage.OpCompleted)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %q, want completed after resume", op.Status)
	}
}
