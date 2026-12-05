package operation

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeLoader returns a fixed task and state, so a service test drives the compiler
// and gateway against a mandate it controls without loading real task state.
type fakeLoader struct {
	task  agent.Task
	state agent.State
	err   error
}

func (f fakeLoader) LoadTask(context.Context, string) (agent.Task, error) {
	return f.task, f.err
}

func (f fakeLoader) LoadState(context.Context, string) (agent.State, error) {
	return f.state, f.err
}

// fakeCompiler returns a fixed action or a fixed rejection, so a test can choose
// exactly what the pipeline authorizes without a real tool schema.
type fakeCompiler struct {
	action shadway.Action
	err    error
}

func (f fakeCompiler) CompileLive(context.Context, agent.Task, agent.State, shadway.ProposedAction) (shadway.Action, error) {
	return f.action, f.err
}

// fakeExecutor records its calls and returns a fixed outcome, so a test can drive
// the settle branches (complete, reschedule, indeterminate) deterministically.
type fakeExecutor struct {
	outcome channel.ExecuteOutcome
	err     error
	calls   int
	lastKey string
	lastReq channel.ExecuteRequest
}

func (f *fakeExecutor) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	f.calls++
	f.lastKey = req.IdempotencyKey
	f.lastReq = req
	return f.outcome, f.err
}

// allowingTask is a task whose mandate allows email.search and whose grant carries
// the email capability, so the gateway allows and dispatch finds a grant.
func allowingTask(taskID string) agent.Task {
	return agent.Task{
		ID: taskID,
		Mandate: shadway.Mandate{
			Version:   1,
			ExpiresAt: time.Now().Add(time.Hour),
			Allow:     []shadway.Rule{{ID: "r1", Action: "email.search"}},
		},
		Grants: []shadway.Grant{{Capability: "email"}},
	}
}

// readAction is the action the fake compiler yields for an allowed lookup. A nil
// consequence makes the requirements layer a pass-through, isolating the gateway
// verdict.
func readAction() shadway.Action {
	return shadway.Action{
		Name:   "email.search",
		Effect: shadway.EffectRead,
		Params: map[string]any{"query": "invoice"},
	}
}

// claimRunningOp claims a running phone.call operation, the state a live call is in
// when its agent invokes an action.
func claimRunningOp(t *testing.T, s *storage.Store, orgID, mandateID, taskID, key string, bounds []byte) storage.Operation {
	t.Helper()
	ctx := context.Background()
	op, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "phone.call", RunMode: "event", MaxSpendMinor: 100_00, MaxOpenPerMandate: 8, Bounds: bounds,
	})
	if err != nil {
		t.Fatalf("claim op: %v", err)
	}
	v := op.StateVersion
	running, err := s.AdvanceOperation(ctx, op.ID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning})
	if err != nil {
		t.Fatalf("transition running: %v", err)
	}
	return running
}

// claimAndLease claims one invocation against an operation and leases it, returning
// the leased row (running, lease held) the runner would hand to Settle.
func claimAndLease(t *testing.T, s *storage.Store, opID, orgID, action string) storage.OperationInvocation {
	t.Helper()
	ctx := context.Background()
	inv, _, err := s.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: opID, OrgID: orgID, Mode: "test", ProviderToolCallID: "tc-" + action,
		ActionName: action, Params: []byte(`{"query":"invoice"}`), ParamsDigest: "d1",
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}
	return leaseInvocation(t, s, "test-worker", inv.ID)
}

func findInvocationByID(list []storage.OperationInvocation, id string) *storage.OperationInvocation {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func newInvocationService(t *testing.T, s *storage.Store, loader TaskStateLoader, compiler LiveCompiler, executor ActionExecutor) *InvocationService {
	t.Helper()
	svc, err := NewInvocationService(InvocationDeps{
		Store: s, Loader: loader, Compiler: compiler, Executor: executor,
		Clock: realClock{}, Logger: discardLogger(),
	}, InvocationConfig{})
	if err != nil {
		t.Fatalf("new invocation service: %v", err)
	}
	return svc
}

// TestInvocationServiceAllowDispatches proves an allowed inline lookup runs through
// the executor under the invocation's deterministic key and completes with the
// projected result.
func TestInvocationServiceAllowDispatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{
		OK: true, Output: map[string]any{"count": 3},
	}}}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationCompleted {
		t.Fatalf("status = %q (%q), want completed", got.Status, got.ErrorCode)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls = %d, want 1", exec.calls)
	}
	wantKey := "exec:" + taskID + ":inv:" + inv.ID
	if exec.lastKey != wantKey {
		t.Fatalf("idempotency key = %q, want %q", exec.lastKey, wantKey)
	}
	if len(got.Result) == 0 {
		t.Fatal("completed invocation has no result recorded")
	}
}

// TestInvocationServiceEnqueuesDelivery proves that settling a terminal invocation
// on an event-mode operation enqueues its live-call delivery and kicks the command
// dispatcher, so the result reaches the call.
func TestInvocationServiceEnqueuesDelivery(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{
		OK: true, Output: map[string]any{"count": 3},
	}}}
	var kicks int
	svc, err := NewInvocationService(InvocationDeps{
		Store: s, Loader: fakeLoader{task: allowingTask(taskID)}, Compiler: fakeCompiler{action: readAction()},
		Executor: exec, Clock: realClock{}, Logger: discardLogger(),
		CommandKick: func() { kicks++ },
	}, InvocationConfig{})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}

	if _, err := svc.Settle(ctx, inv); err != nil {
		t.Fatalf("settle: %v", err)
	}

	var found bool
	for _, c := range claimCommandsOf(t, op.ID) {
		if c.Kind == CmdDeliverInvocationResult {
			found = true
		}
	}
	if !found {
		t.Fatal("no delivery command enqueued for the settled invocation")
	}
	if kicks != 1 {
		t.Fatalf("command kicks = %d, want 1", kicks)
	}
}

// TestInvocationServiceDeniesWhenOperationNotLive proves an action into an
// operation that is not running is declined, never executed.
func TestInvocationServiceDeniesWhenOperationNotLive(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	// Claim but leave the operation queued, not running.
	op, _, err := s.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:" + taskID + ":0:0", OrgID: orgID, Mode: "test", TaskID: taskID,
		MandateID: mandateID, Kind: "phone.call", RunMode: "event", MaxOpenPerMandate: 8,
	})
	if err != nil {
		t.Fatalf("claim op: %v", err)
	}
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrOperationNotLive {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrOperationNotLive)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran for a dead operation")
	}
}

// TestInvocationServiceDeniesOutOfBounds proves a tool outside the operation's
// manifest ceiling is refused before compilation.
func TestInvocationServiceDeniesOutOfBounds(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", []byte(`{"tools":["sms.send"]}`))
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrOutOfBounds {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrOutOfBounds)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran for an out-of-bounds tool")
	}
}

// TestInvocationServiceDeniesCompileRejection proves a compiler rejection settles
// the invocation denied with the rejection reason, so the phone ingress can turn
// it into a repair.
func TestInvocationServiceDeniesCompileRejection(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	reject := &agent.ProposalError{
		Proposal: shadway.ProposedAction{Name: "email.search"}, Reason: agent.RejectSchemaMismatch,
		Fields: []string{"query"},
	}
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{err: reject}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != string(agent.RejectSchemaMismatch) {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, agent.RejectSchemaMismatch)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran for a rejected proposal")
	}
}

// TestInvocationServiceDeniesNoGrant proves an allowed action whose capability the
// task holds no grant for is surfaced as a no-grant denial, never dispatched.
func TestInvocationServiceDeniesNoGrant(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	task := allowingTask(taskID)
	task.Grants = nil // mandate allows, task holds no grant: issuance drift
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: task}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != agent.ErrCodeNoGrant {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, agent.ErrCodeNoGrant)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran without a grant")
	}
}

// allowingChildTask is a task whose mandate allows a browser.run child operation and
// whose grant carries the browser capability, so a live call can place a child.
func allowingChildTask(taskID string) agent.Task {
	return agent.Task{
		ID: taskID,
		Mandate: shadway.Mandate{
			Version:   1,
			ExpiresAt: time.Now().Add(time.Hour),
			Allow:     []shadway.Rule{{ID: "r1", Action: "browser.run"}},
		},
		Grants: []shadway.Grant{{Capability: "browser"}},
	}
}

// childAction is an operation-mode action a live call invokes to place a browser run.
func childAction() shadway.Action {
	return shadway.Action{
		Name:      "browser.run",
		Effect:    shadway.EffectRead,
		Execution: shadway.ExecutionOperation,
		Params:    map[string]any{"objective": "check the order status"},
	}
}

// claimChildOp claims a queued child operation row linked to a parent, so a placement
// result the fake executor returns points at a real operation (the child_operation_id
// foreign key holds) as the provider's claim would have written.
func claimChildOp(t *testing.T, s *storage.Store, orgID, mandateID, taskID, key, parentID, originInvID string) storage.Operation {
	t.Helper()
	op, _, err := s.ClaimOperation(context.Background(), storage.NewOperation{
		ExecutionKey: key, OrgID: orgID, Mode: "test", TaskID: taskID, MandateID: mandateID,
		Kind: "browser.run", RunMode: "loop", MaxOpenPerMandate: 8,
		ParentOperationID: parentID, OriginInvocationID: originInvID,
	})
	if err != nil {
		t.Fatalf("claim child op: %v", err)
	}
	return op
}

// TestInvocationServicePlacesChildOperation proves an allowed operation-mode action
// places a durable child, links it to the invocation, threads the parent/origin
// context onto the execute request, and parks the invocation waiting on the child
// (reclassified post-call-ok) rather than settling it.
func TestInvocationServicePlacesChildOperation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "browser.run")
	childOp := claimChildOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":inv:"+inv.ID, op.ID, inv.ID)

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{
		OK:        true,
		Operation: &shadway.OperationPlacement{ID: childOp.ID, Kind: "browser.run", Status: "queued"},
	}}}
	svc := newInvocationService(t, s, fakeLoader{task: allowingChildTask(taskID)}, fakeCompiler{action: childAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationWaiting || got.WaitPhase != storage.InvocationWaitChild {
		t.Fatalf("status/phase = %q/%q, want waiting/child", got.Status, got.WaitPhase)
	}
	if got.ChildOperationID != childOp.ID {
		t.Fatalf("child = %q, want %q", got.ChildOperationID, childOp.ID)
	}
	if got.Continuation != storage.ContinuationPostCallOK {
		t.Fatalf("continuation = %q, want post_call_ok", got.Continuation)
	}
	if exec.calls != 1 {
		t.Fatalf("executor calls = %d, want 1", exec.calls)
	}
	if exec.lastReq.ParentOperationID != op.ID || exec.lastReq.OriginInvocationID != inv.ID {
		t.Fatalf("origin context = %q/%q, want %q/%q",
			exec.lastReq.ParentOperationID, exec.lastReq.OriginInvocationID, op.ID, inv.ID)
	}
}

// TestInvocationServiceRefusesChildRecursion proves a live call is refused a child of
// its own kind (a call spawning a call), before any placement runs.
func TestInvocationServiceRefusesChildRecursion(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "phone.call")

	task := agent.Task{
		ID: taskID,
		Mandate: shadway.Mandate{
			Version: 1, ExpiresAt: time.Now().Add(time.Hour),
			Allow: []shadway.Rule{{ID: "r1", Action: "phone.call"}},
		},
		Grants: []shadway.Grant{{Capability: "phone"}},
	}
	recursive := shadway.Action{Name: "phone.call", Effect: shadway.EffectRead, Execution: shadway.ExecutionOperation}
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: task}, fakeCompiler{action: recursive}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != invErrChildRecursion {
		t.Fatalf("got %q/%q, want denied/%s", got.Status, got.ErrorCode, invErrChildRecursion)
	}
	if exec.calls != 0 {
		t.Fatal("executor placed a recursive child")
	}
}

// TestInvocationServiceGatewayDeny proves a gateway denial (no allow rule matches)
// flows through as a denial with the gateway's reason, exercising the reused
// authorization pipeline.
func TestInvocationServiceGatewayDeny(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	task := allowingTask(taskID)
	task.Mandate.Allow = nil // nothing authorized: default-closed
	exec := &fakeExecutor{}
	svc := newInvocationService(t, s, fakeLoader{task: task}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationDenied || got.ErrorCode != "no_matching_allow" {
		t.Fatalf("got %q/%q, want denied/no_matching_allow", got.Status, got.ErrorCode)
	}
	if exec.calls != 0 {
		t.Fatal("executor ran a gateway-denied action")
	}
}

// TestInvocationServiceReschedulesOnTransportError proves a transport error returns
// the invocation to the queue for another attempt rather than settling it, so a
// blip does not lose the action.
func TestInvocationServiceReschedulesOnTransportError(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{err: context.DeadlineExceeded}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationQueued || got.ErrorCode != invErrExecuteFailed {
		t.Fatalf("got %q/%q, want queued/%s", got.Status, got.ErrorCode, invErrExecuteFailed)
	}
	if got.NextAttemptAt == nil {
		t.Fatal("rescheduled invocation has no next attempt time")
	}
}

// TestInvocationServiceReschedulesOnAdmissionDefer proves a platform admission
// deferral reschedules the same key for the deferred time, counting no failure.
func TestInvocationServiceReschedulesOnAdmissionDefer(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	deferUntil := time.Now().Add(30 * time.Second).UTC()
	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{DeferUntil: deferUntil}}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationQueued || got.ErrorCode != invErrAdmissionDefer {
		t.Fatalf("got %q/%q, want queued/%s", got.Status, got.ErrorCode, invErrAdmissionDefer)
	}
}

// TestInvocationServiceIndeterminate proves an indeterminate outcome settles
// indeterminate: the effect's fate is unknown, so the live turn must not claim
// success.
func TestInvocationServiceIndeterminate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, taskID := seedFixture(t, s)
	op := claimRunningOp(t, s, orgID, mandateID, taskID, "exec:"+taskID+":0:0", nil)
	inv := claimAndLease(t, s, op.ID, orgID, "email.search")

	exec := &fakeExecutor{outcome: channel.ExecuteOutcome{Result: shadway.Result{
		OK: false, Indeterminate: true, Err: "interaction_timeout",
	}}}
	svc := newInvocationService(t, s, fakeLoader{task: allowingTask(taskID)}, fakeCompiler{action: readAction()}, exec)

	got, err := svc.Settle(ctx, inv)
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got.Status != storage.InvocationIndeterminate || got.ErrorCode != "interaction_timeout" {
		t.Fatalf("got %q/%q, want indeterminate/interaction_timeout", got.Status, got.ErrorCode)
	}
}

func TestToolWithinBounds(t *testing.T) {
	cases := []struct {
		name   string
		bounds string
		action string
		want   bool
	}{
		{"no bounds falls through", "", "email.search", true},
		{"no tools key falls through", `{"commit":{"may_commit":true}}`, "email.search", true},
		{"tool in manifest", `{"tools":["email.search","sms.send"]}`, "email.search", true},
		{"tool not in manifest", `{"tools":["sms.send"]}`, "email.search", false},
		{"empty manifest denies all", `{"tools":[]}`, "email.search", false},
		{"malformed bounds fall through", `{not json`, "email.search", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bounds []byte
			if tc.bounds != "" {
				bounds = []byte(tc.bounds)
			}
			if got := toolWithinBounds(bounds, tc.action); got != tc.want {
				t.Fatalf("toolWithinBounds(%q, %q) = %v, want %v", tc.bounds, tc.action, got, tc.want)
			}
		})
	}
}
