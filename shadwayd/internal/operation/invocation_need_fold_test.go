package operation

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// parkInvocationOnApproval drives one invocation through the service until it parks on
// an approval need, returning the parked invocation and the running operation. It is
// the starting state for the answer- and expiry-fold tests.
func parkInvocationOnApproval(t *testing.T, s *storage.Store, orgID, mandateID, taskID string) (storage.OperationInvocation, storage.Operation) {
	t.Helper()
	ctx := context.Background()
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()},
		&fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{OK: true}}})
	parked, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle (park): %v", err)
	}
	if parked.Status != storage.InvocationWaiting || parked.NeedID == "" {
		t.Fatalf("did not park: %q/%q", parked.Status, parked.NeedID)
	}
	return parked, op
}

// TestAnswerNeedResumesParkedInvocation proves an approval answered through the
// operation service resumes the invocation parked on it and kicks the invocation
// runner, so the action re-authorizes and dispatches.
func TestAnswerNeedResumesParkedInvocation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parked, op := parkInvocationOnApproval(t, s, orgID, mandateID, taskID)

	var invKicks, cmdKicks int
	svc := NewService(s, WithClock(realClock{}),
		WithInvocationKick(func() { invKicks++ }),
		WithCommandKick(func() { cmdKicks++ }))

	need, err := s.GetOperationNeed(ctx, parked.NeedID)
	if err != nil {
		t.Fatalf("get need: %v", err)
	}
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: true, ActionDigest: need.ActionDigest}); err != nil {
		t.Fatalf("answer approve: %v", err)
	}

	got, err := s.GetOperationInvocation(ctx, parked.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationQueued {
		t.Fatalf("invocation status = %q, want queued (resumed)", got.Status)
	}
	if invKicks != 1 {
		t.Fatalf("invocation kicks = %d, want 1", invKicks)
	}
	_ = op
}

// TestAnswerNeedDeniesAndDeliversParkedInvocation proves a denied approval settles the
// parked invocation and enqueues its delivery so the call hears the refusal.
func TestAnswerNeedDeniesAndDeliversParkedInvocation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parked, op := parkInvocationOnApproval(t, s, orgID, mandateID, taskID)

	var cmdKicks int
	svc := NewService(s, WithClock(realClock{}), WithCommandKick(func() { cmdKicks++ }))

	need, err := s.GetOperationNeed(ctx, parked.NeedID)
	if err != nil {
		t.Fatalf("get need: %v", err)
	}
	if err := svc.AnswerNeed(ctx, need.ID, NeedAnswer{Approve: false, ActionDigest: need.ActionDigest}); err != nil {
		t.Fatalf("answer deny: %v", err)
	}

	got, err := s.GetOperationInvocation(ctx, parked.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrApprovalDenied {
		t.Fatalf("invocation = %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrApprovalDenied)
	}
	if !hasDeliveryCommand(t, s, op.ID) {
		t.Fatal("no delivery command enqueued for the denied invocation")
	}
	if cmdKicks != 1 {
		t.Fatalf("command kicks = %d, want 1", cmdKicks)
	}
}

// TestSettleInvocationDeniedOnNeed proves the shared fold, which the need-expiry sweep
// uses, settles a parked invocation terminally and enqueues its delivery.
func TestSettleInvocationDeniedOnNeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parked, op := parkInvocationOnApproval(t, s, orgID, mandateID, taskID)

	var cmdKicks int
	if err := settleInvocationDeniedOnNeed(ctx, s, func() { cmdKicks++ }, parked.NeedID,
		invErrApprovalTimedOut, time.Now().UTC(), discardLogger()); err != nil {
		t.Fatalf("fold: %v", err)
	}

	got, err := s.GetOperationInvocation(ctx, parked.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrApprovalTimedOut {
		t.Fatalf("invocation = %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrApprovalTimedOut)
	}
	if !hasDeliveryCommand(t, s, op.ID) {
		t.Fatal("no delivery command enqueued on need expiry")
	}
	if cmdKicks != 1 {
		t.Fatalf("command kicks = %d, want 1", cmdKicks)
	}
}

func hasDeliveryCommand(t *testing.T, s *storage.Store, opID string) bool {
	t.Helper()
	for _, c := range claimCommandsOf(t, opID) {
		if c.Kind == CmdDeliverInvocationResult {
			return true
		}
	}
	return false
}
