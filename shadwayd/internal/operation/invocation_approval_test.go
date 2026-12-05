package operation

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// escalatingTask allows email.search but declares it as always requiring approval,
// so the gateway returns Pause and the invocation must open an approval need.
func escalatingTask(taskID string) agent.Task {
	task := allowingTask(taskID)
	task.Mandate.Escalation = shadway.Escalation{RequireApproval: []string{"email.search"}}
	return task
}

// answerNeed marks a pending need answered directly in the store, the state the
// operation service's answer path leaves it in, so an invocation-service test can
// drive the resume pass without the full control-plane service.
func answerNeed(t *testing.T, s *storage.Store, op storage.Operation, needID string) {
	t.Helper()
	v := op.StateVersion
	if _, _, err := s.AnswerOperationNeed(context.Background(), op.ID, storage.OpFence{Version: &v}, storage.AnswerNeed{
		NeedID: needID, Approve: true, At: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("answer need: %v", err)
	}
}

// reLease re-leases a queued invocation after it was resumed, returning the leased
// row the runner would hand back to Settle.
func reLease(t *testing.T, s *storage.Store, id string) storage.OperationInvocation {
	t.Helper()
	return leaseInvocation(t, s, "test-worker-2", id)
}

// TestInvocationServicePauseOpensApprovalNeed proves a live action the gateway pauses
// opens a non-parking approval need and parks the invocation on it, executing
// nothing. The phone operation stays running so the call keeps talking.
func TestInvocationServicePauseOpensApprovalNeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationWaiting || got.WaitPhase != storage.InvocationWaitApproval {
		t.Fatalf("got %q/%q, want waiting/approval", got.Status, got.WaitPhase)
	}
	if got.NeedID == "" {
		t.Fatal("parked invocation carries no need id")
	}
	if exec.calls != 0 {
		t.Fatal("executor ran an action awaiting approval")
	}

	// The operation stays running: the call is live while the approval waits.
	after, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	if after.Status != storage.OpRunning {
		t.Fatalf("operation status = %q, want running (non-parking need)", after.Status)
	}

	need, err := s.GetOperationNeed(ctx, got.NeedID)
	if err != nil {
		t.Fatalf("get need: %v", err)
	}
	if need.Kind != storage.NeedApproval || need.Status != storage.NeedPending {
		t.Fatalf("need = %q/%q, want approval/pending", need.Kind, need.Status)
	}
	if need.ActionDigest != agent.ActionDigest(readAction()) {
		t.Fatal("approval need is not bound to the action digest")
	}
}

// TestInvocationServiceResumesApprovedAction proves that once the approval need is
// answered and the invocation resumed, the resume pass clears the pause and
// dispatches the action.
func TestInvocationServiceResumesApprovedAction(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{
		OK: true, Output: map[string]any{"count": 3},
	}}}
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	parked, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle (park): %v", err)
	}
	if parked.Status != storage.InvocationWaiting {
		t.Fatalf("park status = %q, want waiting", parked.Status)
	}

	// A person approves: the need is answered and the invocation returned to the queue.
	running, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	answerNeed(t, s, running, parked.NeedID)
	if _, err := s.ResumeOperationInvocation(ctx, parked.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}

	resumed := reLease(t, s, parked.ID)
	got, err := svc.Settle(ctx, resumed)
	if err != nil {
		t.Fatalf("settle (resume): %v", err)
	}
	if got.Status != storage.InvocationCompleted {
		t.Fatalf("resume status = %q (%q), want completed", got.Status, got.ErrorCode)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls = %d, want 1 (dispatched only after approval)", exec.calls)
	}
}

// TestInvocationServiceApprovalStaleOnDrift proves an approval binds to the exact
// action shape: if the action recompiles to a different digest after approval, it is
// refused rather than run under a stale decision.
func TestInvocationServiceApprovalStaleOnDrift(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{OK: true}}}
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	parked, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle (park): %v", err)
	}
	running, err := s.GetOperation(ctx, op.ID)
	if err != nil {
		t.Fatalf("get op: %v", err)
	}
	answerNeed(t, s, running, parked.NeedID)
	if _, err := s.ResumeOperationInvocation(ctx, parked.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	resumed := reLease(t, s, parked.ID)

	// The action now compiles to a different shape than the one approved.
	drifted := readAction()
	drifted.Params = map[string]any{"query": "something else"}
	svc.compiler = fakeCompiler{action: drifted}

	got, err := svc.Settle(ctx, resumed)
	if err != nil {
		t.Fatalf("settle (drift): %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrApprovalStale {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrApprovalStale)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran a drifted action under a stale approval")
	}
}

// TestInvocationServiceProtectedSinkDenies proves a pause no approval can clear (a
// protected value a sink cannot hold) is refused outright rather than parked on an
// unanswerable approval need.
func TestInvocationServiceProtectedSinkDenies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	blocked := readAction()
	blocked.BlockedProtectedDisclosures = []shadway.BlockedProtectedDisclosure{{Alias: "ssn", Sink: protecteddata.SinkPhoneCounterparty, Reason: "sink cannot hold a full secret"}}
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: blocked}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrApprovalUnavailable {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrApprovalUnavailable)
	}
	if got.NeedID != "" {
		t.Fatal("opened an approval need for an unapprovable pause")
	}
	if exec.calls != 0 {
		t.Fatal("executor ran a blocked-disclosure action")
	}
}

// TestInvocationServiceNeedPendingDenies proves a live action cannot open a second
// need while another is pending: it is refused for now rather than racing the
// one-pending index.
func TestInvocationServiceNeedPendingDenies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	// A different need is already open on the call.
	if _, err := s.RaiseInvocationNeed(ctx, storage.InvocationNeed{
		OperationID: op.ID, Kind: storage.NeedApproval, Question: "other", ActionDigest: "other-digest",
	}); err != nil {
		t.Fatalf("seed pending need: %v", err)
	}

	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrNeedPending {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrNeedPending)
	}
}

// TestInvocationServiceAdoptsMatchingPendingNeed proves a redrive whose park was lost
// to a lease takeover adopts the pending approval need for the same action rather
// than being stranded behind it.
func TestInvocationServiceAdoptsMatchingPendingNeed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	// The approval need for this exact action already exists (a park that a takeover
	// lost between raising the need and parking on it).
	existing, err := s.RaiseInvocationNeed(ctx, storage.InvocationNeed{
		OperationID: op.ID, Kind: storage.NeedApproval, ActionDigest: agent.ActionDigest(readAction()),
	})
	if err != nil {
		t.Fatalf("seed matching need: %v", err)
	}

	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: escalatingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationWaiting || got.NeedID != existing.ID {
		t.Fatalf("got %q/need %q, want waiting on adopted need %q", got.Status, got.NeedID, existing.ID)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran while awaiting approval")
	}
}
