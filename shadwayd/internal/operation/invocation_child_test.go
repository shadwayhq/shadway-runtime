package operation

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeChildDriver is an event driver for the parent kind (phone.call) that records
// its child-settled calls and, when asked, settles the parent — standing in for the
// phone driver's call_ended_waiting_children fold without the vendor plumbing.
type fakeChildDriver struct {
	clock shadway.Clock

	mu            sync.Mutex
	settledChild  []string
	settleOnChild bool
}

func (*fakeChildDriver) Kind() string { return "phone.call" }
func (*fakeChildDriver) Mode() Mode   { return ModeEvent }

func (*fakeChildDriver) Ingest(context.Context, *Mutation, shadway.ExternalEvent) error { return nil }
func (*fakeChildDriver) Observe(context.Context, *Handle) error                         { return nil }
func (*fakeChildDriver) OnAuthorityChanged(context.Context, *Mutation, Authority) error { return nil }
func (*fakeChildDriver) OnCancel(context.Context, *Mutation, string) error              { return nil }
func (*fakeChildDriver) Execute(context.Context, Command) error                         { return nil }

func (d *fakeChildDriver) OnChildSettled(ctx context.Context, m *Mutation, child storage.Operation) error {
	d.mu.Lock()
	d.settledChild = append(d.settledChild, child.ID)
	d.mu.Unlock()
	if d.settleOnChild {
		return m.Settle(ctx, storage.OpCompleted, "", "children done", nil)
	}
	return nil
}

// settleChildCompleted advances a queued child operation to completed with a summary,
// as its own driver would, so the parent fold has a terminal child to read.
func settleChildCompleted(t *testing.T, s *storage.Store, childID, summary string) {
	t.Helper()
	ctx := context.Background()
	child, err := s.GetOperation(ctx, childID)
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	v := child.StateVersion
	running, err := s.AdvanceOperation(ctx, childID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning})
	if err != nil {
		t.Fatalf("child running: %v", err)
	}
	now := time.Now().UTC()
	v = running.StateVersion
	if _, err := s.AdvanceOperation(ctx, childID, storage.OpFence{Version: &v}, storage.OpAdvance{
		Status: storage.OpCompleted, ProgressSummary: &summary, FinishedAt: &now, ReleaseLease: true,
	}); err != nil {
		t.Fatalf("child completed: %v", err)
	}
}

// waitInvocationOnChild claims and leases an invocation, then parks it waiting on a
// child, mirroring what dispatchChild does after a placement.
func waitInvocationOnChild(t *testing.T, s *storage.Store, parentOpID, orgID, action, childID string) storage.OperationInvocation {
	t.Helper()
	ctx := context.Background()
	inv := claimAndLease(t, s, parentOpID, orgID, action)
	if err := s.SetOperationInvocationChild(ctx, inv.ID, childID); err != nil {
		t.Fatalf("set child: %v", err)
	}
	waiting, err := s.WaitInvocationOnChild(ctx, inv.ID, inv.LeaseToken, childID)
	if err != nil {
		t.Fatalf("wait on child: %v", err)
	}
	return waiting
}

// TestRouteChildSettledFoldsInvocation proves a settled child folds into the
// invocation that placed it: the invocation completes with the child's summary, a
// delivery command is enqueued into the live call, and the parent driver's
// child-settled hook runs. Mid-call (parent not waiting on children) the hook leaves
// the parent running.
func TestRouteChildSettledFoldsInvocation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parent := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, parent.ID, orgID, "browser.run")
	child := claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":inv:"+inv.ID, parent.ID, inv.ID)
	// Re-park the leased invocation on the child (claimAndLease already leased it).
	if err := s.SetOperationInvocationChild(ctx, inv.ID, child.ID); err != nil {
		t.Fatalf("set child: %v", err)
	}
	if _, err := s.WaitInvocationOnChild(ctx, inv.ID, inv.LeaseToken, child.ID); err != nil {
		t.Fatalf("wait on child: %v", err)
	}
	settleChildCompleted(t, s, child.ID, "the order shipped Tuesday")

	kicks := 0
	driver := &fakeChildDriver{clock: realClock{}}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver),
		WithCommandKick(func() { kicks++ }))

	if err := svc.RouteChildSettled(ctx, child.ID); err != nil {
		t.Fatalf("route child settled: %v", err)
	}

	got, err := s.GetOperationInvocation(ctx, inv.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationCompleted {
		t.Fatalf("invocation status = %q, want completed", got.Status)
	}
	var result map[string]any
	if err := json.Unmarshal(got.Result, &result); err != nil {
		t.Fatalf("result not JSON: %v", err)
	}
	if result["summary"] != "the order shipped Tuesday" {
		t.Fatalf("summary = %v, want the child's", result["summary"])
	}
	if kicks == 0 {
		t.Fatal("no delivery command kicked for the settled invocation")
	}
	driver.mu.Lock()
	settledCount := len(driver.settledChild)
	driver.mu.Unlock()
	if settledCount != 1 {
		t.Fatalf("child-settled hook calls = %d, want 1", settledCount)
	}
	// Mid-call: the parent stays running; nothing settled it.
	parentNow, err := s.GetOperation(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if parentNow.Status != storage.OpRunning {
		t.Fatalf("parent status = %q, want running", parentNow.Status)
	}
}

// TestRouteChildSettledDeliversFailure proves a child that failed folds into a failed
// invocation carrying the child's error code, still delivered so the call hears it.
func TestRouteChildSettledDeliversFailure(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parent := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := waitInvocationOnChild(t, s, parent.ID, orgID, "browser.run",
		claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":child", parent.ID, "").ID)

	child, err := s.GetOperation(ctx, inv.ChildOperationID)
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	v := child.StateVersion
	running, err := s.AdvanceOperation(ctx, child.ID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning})
	if err != nil {
		t.Fatalf("child running: %v", err)
	}
	now := time.Now().UTC()
	code := "navigation_failed"
	v = running.StateVersion
	if _, err := s.AdvanceOperation(ctx, child.ID, storage.OpFence{Version: &v}, storage.OpAdvance{
		Status: storage.OpFailed, ErrorCode: &code, FinishedAt: &now, ReleaseLease: true,
	}); err != nil {
		t.Fatalf("child failed: %v", err)
	}

	svc := NewService(s, WithClock(realClock{}))
	if err := svc.RouteChildSettled(ctx, child.ID); err != nil {
		t.Fatalf("route child settled: %v", err)
	}

	got, err := s.GetOperationInvocation(ctx, inv.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationFailed || got.ErrorCode != code {
		t.Fatalf("invocation = %q/%q, want failed/%s", got.Status, got.ErrorCode, code)
	}
}

// TestRouteChildSettledIsIdempotent proves a redelivered child wake folds the
// invocation only once: the second route is a no-op, not a double settle.
func TestRouteChildSettledIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parent := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := waitInvocationOnChild(t, s, parent.ID, orgID, "browser.run",
		claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":child", parent.ID, "").ID)
	settleChildCompleted(t, s, inv.ChildOperationID, "done")

	svc := NewService(s, WithClock(realClock{}))
	if err := svc.RouteChildSettled(ctx, inv.ChildOperationID); err != nil {
		t.Fatalf("route 1: %v", err)
	}
	if err := svc.RouteChildSettled(ctx, inv.ChildOperationID); err != nil {
		t.Fatalf("route 2: %v", err)
	}
	got, err := s.GetOperationInvocation(ctx, inv.ID)
	if err != nil {
		t.Fatalf("get invocation: %v", err)
	}
	if got.Status != storage.InvocationCompleted {
		t.Fatalf("invocation status = %q, want completed", got.Status)
	}
}

// TestInvocationServiceRefusesChildDepth proves a placement is refused once the chain
// of operations nests to the depth limit, before any executor call.
func TestInvocationServiceRefusesChildDepth(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	root := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	mid := claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":mid", root.ID, "")
	deep := claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":deep", mid.ID, "")
	v := deep.StateVersion
	if _, err := s.AdvanceOperation(ctx, deep.ID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning}); err != nil {
		t.Fatalf("deep running: %v", err)
	}
	inv := claimAndLease(t, s, deep.ID, orgID, "email.send")

	task := agent.Task{
		ID: taskID,
		Mandate: shadway.Mandate{
			Version: 1, ExpiresAt: time.Now().Add(time.Hour),
			Allow: []shadway.Rule{{ID: "r1", Action: "email.send"}},
		},
		Grants: []shadway.Grant{{Capability: "email"}},
	}
	action := shadway.Action{Name: "email.send", Effect: shadway.EffectRead, Execution: shadway.ExecutionOperation}
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: task}, fakeCompiler{action: action}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrChildDepthExceeded {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrChildDepthExceeded)
	}
	if exec.calls != 0 {
		t.Fatal("executor placed a child past the depth limit")
	}
}

// TestServiceCancelCascadesToChildren proves canceling an operation stamps a cancel
// on the open children it placed, so hanging up a call stops the work it spawned.
func TestServiceCancelCascadesToChildren(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parent := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	child := claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":child", parent.ID, "")

	svc := NewService(s, WithClock(realClock{}))
	if _, err := svc.Cancel(ctx, parent.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	childNow, err := s.GetOperation(ctx, child.ID)
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	if childNow.CancelRequestedAt == nil {
		t.Fatal("child cancel was not cascaded from the parent")
	}
}

// TestRouteChildSettledSettlesWaitingParent proves the fold settles a parent that was
// kept open past its media end, once its child-settled hook sees no children left.
func TestRouteChildSettledSettlesWaitingParent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	parent := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := waitInvocationOnChild(t, s, parent.ID, orgID, "browser.run",
		claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":child", parent.ID, "").ID)
	settleChildCompleted(t, s, inv.ChildOperationID, "done")

	driver := &fakeChildDriver{clock: realClock{}, settleOnChild: true}
	svc := NewService(s, WithClock(realClock{}), WithEventDrivers(driver))
	if err := svc.RouteChildSettled(ctx, inv.ChildOperationID); err != nil {
		t.Fatalf("route child settled: %v", err)
	}

	parentNow, err := s.GetOperation(ctx, parent.ID)
	if err != nil {
		t.Fatalf("get parent: %v", err)
	}
	if parentNow.Status != storage.OpCompleted {
		t.Fatalf("parent status = %q, want completed", parentNow.Status)
	}
}
