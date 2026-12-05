package phonebind

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// errCallGone stands in for the vendor's not-found response in the fake control.
var errCallGone = errors.New("phonebind test: call gone")

// fakeLiveControl records the mid-call vendor operations the driver drives, so a
// test can prove a stop or an authority push reached the provider. It is the
// phonebind-side stand-in for the provider's Retell-backed LiveControl (which the
// module boundary keeps out of this package's tests).
type fakeLiveControl struct {
	mu      sync.Mutex
	stops   []string
	updates map[string][]phone.LiveUpdate
	calls   map[string]phone.Call
	// failUpdates fails that many live updates with a transient error before
	// one goes through, as Retell does on a 5xx or a timeout.
	failUpdates int
}

func newFakeLiveControl() *fakeLiveControl {
	return &fakeLiveControl{updates: map[string][]phone.LiveUpdate{}, calls: map[string]phone.Call{}}
}

func (f *fakeLiveControl) StopCall(_ context.Context, callID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops = append(f.stops, callID)
	return nil
}

func (f *fakeLiveControl) UpdateLiveCall(_ context.Context, callID string, u phone.LiveUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failUpdates > 0 {
		f.failUpdates--
		return errUpdateFailed
	}
	f.updates[callID] = append(f.updates[callID], u)
	return nil
}

func (f *fakeLiveControl) GetCall(_ context.Context, callID string) (phone.Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.calls[callID]
	if !ok {
		return phone.Call{}, errCallGone
	}
	return c, nil
}

func (f *fakeLiveControl) NotFound(err error) bool      { return errors.Is(err, errCallGone) }
func (f *fakeLiveControl) Indeterminate(err error) bool { return false }

func (f *fakeLiveControl) stopped() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.stops...)
}

func (f *fakeLiveControl) pushed(callID string) []phone.LiveUpdate {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]phone.LiveUpdate(nil), f.updates[callID]...)
}

// opDriverFixture is a phone event driver wired over the real store and a fake
// live-call control, plus the operation service the ingress tap and control plane
// call. It stands up one placed call ready to be advanced by webhooks.
type opDriverFixture struct {
	store   *storage.Store
	svc     *operation.Service
	driver  *OpDriver
	control *fakeLiveControl
	deriver *fakeDeriver
	clock   *testClock
	opID    string
	callID  string
	mandate string
}

// fakeDeriver scripts the release gate's private inference so a delivery test can
// exercise declassification without a real model.
type fakeDeriver struct {
	value      any
	sufficient bool
}

func (d *fakeDeriver) Derive(context.Context, string, release.Purpose, map[string]any) (any, bool, error) {
	return d.value, d.sufficient, nil
}

func newOpDriverFixture(t *testing.T) *opDriverFixture {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)

	orgID, mandateID, taskID := seedPhoneFixture(t, dsn)
	clock := &testClock{t: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)}
	control := newFakeLiveControl()
	driver := NewOpDriver(store, control, newToolManifest(offeredSpecs()), clock)
	// Wire the declassification gate with a scripted deriver so the delivery command
	// exercises the release path without a real model.
	deriver := &fakeDeriver{}
	driver.SetLiveRelease(NewLiveRelease(release.New(release.Deps{Deriver: deriver}), store))
	svc := operation.NewService(store, operation.WithClock(clock), operation.WithEventDrivers(driver))

	execKey := "exec:" + taskID + ":0:0"
	// A unique vendor call id per fixture: the shared test database enforces a
	// unique provider_call_id, so a fixed id would collide across tests.
	callID := "call_" + taskID
	_, op, inserted, err := store.ClaimPhoneCallWithOperation(ctx, storage.NewPhoneCall{
		OperationID: execKey, OrgID: orgID, Mode: "test", TaskID: taskID,
		Ref: "num:+15551230000", Action: phone.ActionCall, Direction: "outbound",
		FromNumber: "+15551230000", ToNumber: "+15559990000", RequestHash: "h",
		Objective: "confirm the appointment",
	}, mandateID, claimBounds([]string{"email.send", phone.ActionGetCall}), 8)
	if err != nil || !inserted {
		t.Fatalf("dual-write claim: inserted=%v err=%v", inserted, err)
	}
	// Adopt the vendor call id the way the create response (or the correlator) would.
	if _, err := store.AdvancePhoneCall(ctx, execKey, storage.PhoneCallUpdate{
		Status: storage.CallRegistered, ProviderCallID: callID,
	}); err != nil {
		t.Fatalf("adopt call id: %v", err)
	}
	control.calls[callID] = phone.Call{ID: callID, Status: phone.StatusOngoing}

	return &opDriverFixture{
		store: store, svc: svc, driver: driver, control: control, deriver: deriver, clock: clock,
		opID: op.ID, callID: callID, mandate: mandateID,
	}
}

func (f *opDriverFixture) ingest(t *testing.T, kind, eventID string, payload map[string]any) {
	t.Helper()
	ev := shadway.ExternalEvent{
		Provider: "phone", ProviderEventID: eventID, Capability: "phone", Kind: kind, Payload: payload,
	}
	if err := f.svc.Ingest(context.Background(), f.opID, ev); err != nil {
		t.Fatalf("ingest %s: %v", kind, err)
	}
}

func (f *opDriverFixture) op(t *testing.T) storage.Operation {
	t.Helper()
	op, err := f.store.GetOperation(context.Background(), f.opID)
	if err != nil {
		t.Fatalf("get operation: %v", err)
	}
	return op
}

// runCommands executes this operation's pending commands the way the runner's
// command sweep does, so a test can drive the outbox to the provider.
func (f *opDriverFixture) runCommands(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	cmds, err := f.store.ClaimPendingOperationCommands(ctx, 64)
	if err != nil {
		t.Fatalf("claim commands: %v", err)
	}
	for _, c := range cmds {
		if c.OperationID != f.opID {
			continue
		}
		if err := f.driver.Execute(ctx, operation.Command{
			ID: c.ID, OperationID: c.OperationID, Kind: c.Kind, Payload: c.Payload,
		}); err != nil {
			t.Fatalf("execute %s: %v", c.Kind, err)
		}
		if err := f.store.MarkOperationCommandSent(ctx, c.ID); err != nil {
			t.Fatalf("mark sent: %v", err)
		}
	}
}

// TestPhoneOperationDeliversPublicResult proves the delivery command injects a
// directly-releasable (public) result into the call, claims the delivery so it cannot
// repeat, and a second execution pushes nothing.
func TestPhoneOperationDeliversPublicResult(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()

	inv := f.completeInvocation(t,
		[]byte(`{"hours":"9 to 5"}`),
		[]byte(`{"hours":{"confidentiality":"public"}}`),
		nil,
	)

	cmd := deliveryCommand(t, f.opID, inv.ID)
	if err := f.driver.Execute(ctx, cmd); err != nil {
		t.Fatalf("execute delivery: %v", err)
	}

	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 {
		t.Fatalf("pushed %d updates, want 1", len(pushed))
	}
	if !strings.Contains(pushed[0].AdditionalContext, "9 to 5") {
		t.Fatalf("delivered context %q omits the public field", pushed[0].AdditionalContext)
	}
	if !pushed[0].TriggerResponse {
		t.Fatal("delivery must trigger the agent to respond")
	}

	// The delivery was claimed, so a second execution (a retry or the recovery scan)
	// pushes nothing.
	if err := f.driver.Execute(ctx, cmd); err != nil {
		t.Fatalf("second execute: %v", err)
	}
	if again := f.control.pushed(f.callID); len(again) != 1 {
		t.Fatalf("second execute pushed again: %d updates total", len(again))
	}
}

// TestPhoneOperationDerivesRestrictedResult proves the delivery command declassifies
// a restricted result: it injects only the derived bounded fact answering the call's
// question, never the underlying private data.
func TestPhoneOperationDerivesRestrictedResult(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()
	f.deriver.value = true
	f.deriver.sufficient = true

	inv := f.completeInvocation(t,
		[]byte(`{"tuesday":"psychiatrist 9am","balance":"$4,210"}`),
		[]byte(`{"tuesday":{"confidentiality":"private"},"balance":{"confidentiality":"private"}}`),
		[]byte(`{"question":"Is Tuesday at 2pm free?","expect":"boolean"}`),
	)

	if err := f.driver.Execute(ctx, deliveryCommand(t, f.opID, inv.ID)); err != nil {
		t.Fatalf("execute delivery: %v", err)
	}
	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 {
		t.Fatalf("pushed %d updates, want 1", len(pushed))
	}
	got := pushed[0].AdditionalContext
	if !strings.Contains(got, "true") {
		t.Fatalf("delivered context %q omits the derived answer", got)
	}
	if strings.Contains(got, "psychiatrist") || strings.Contains(got, "4,210") {
		t.Fatalf("delivered context %q leaked the private source data", got)
	}
}

// errUpdateFailed is a transient live-update failure: not NotFound, so the
// delivery must retry rather than treat the call as gone.
var errUpdateFailed = errors.New("retell: 503")

// TestPhoneOperationRetriesAFailedDelivery proves a lookup result whose push into
// the call failed is pushed again on retry, not counted as delivered and lost.
func TestPhoneOperationRetriesAFailedDelivery(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()
	inv := f.completeInvocation(t, []byte(`{"slot":"Thursday at 2"}`), []byte(`{}`), []byte(`{"question":"When is the next slot?","expect":"string"}`))

	f.control.failUpdates = 1
	if err := f.driver.Execute(ctx, deliveryCommand(t, f.opID, inv.ID)); err == nil {
		t.Fatal("a failed push reported success, so the runner would not retry it")
	}
	if err := f.driver.Execute(ctx, deliveryCommand(t, f.opID, inv.ID)); err != nil {
		t.Fatalf("retry delivery: %v", err)
	}
	if pushed := f.control.pushed(f.callID); len(pushed) != 1 {
		t.Fatalf("pushed %d updates after the retry, want 1", len(pushed))
	}
	// Delivered once, it stays delivered: a further run pushes nothing.
	if err := f.driver.Execute(ctx, deliveryCommand(t, f.opID, inv.ID)); err != nil {
		t.Fatal(err)
	}
	if pushed := f.control.pushed(f.callID); len(pushed) != 1 {
		t.Fatalf("pushed %d updates, want the result delivered once", len(pushed))
	}
}

// TestPhoneOperationNamesWhatAResultAnswers proves a result pushed into the call says
// which request it answers, so with two lookups out the agent can't pair an answer
// with the wrong question.
func TestPhoneOperationNamesWhatAResultAnswers(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()
	inv := f.completeInvocation(t, []byte(`{"slot":"Thursday at 2"}`), []byte(`{}`), []byte(`{"question":"When is the next slot?","expect":"string"}`))

	if err := f.driver.Execute(ctx, deliveryCommand(t, f.opID, inv.ID)); err != nil {
		t.Fatal(err)
	}
	pushed := f.control.pushed(f.callID)
	if len(pushed) != 1 || !strings.Contains(pushed[0].AdditionalContext, `"When is the next slot?"`) {
		t.Fatalf("pushed = %+v, want the result to name its question", pushed)
	}
}

func deliveryCommand(t *testing.T, opID, invID string) operation.Command {
	t.Helper()
	payload, err := json.Marshal(operation.DeliverInvocationPayload{InvocationID: invID})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return operation.Command{OperationID: opID, Kind: operation.CmdDeliverInvocationResult, Payload: payload}
}

// completeInvocation claims an invocation on the fixture's operation, leases it, and
// completes it with the given result, labels, and declared use, returning the settled
// row.
func (f *opDriverFixture) completeInvocation(t *testing.T, result, labels, use []byte) storage.OperationInvocation {
	t.Helper()
	ctx := context.Background()
	op := f.op(t)
	inv, _, err := f.store.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: f.opID, OrgID: op.OrgID, Mode: op.Mode, ProviderToolCallID: "tc_" + ids.New("t"),
		ActionName: "email.search", Params: []byte(`{}`), ParamsDigest: "d", Use: use,
	})
	if err != nil {
		t.Fatalf("claim invocation: %v", err)
	}
	now := time.Now().UTC()
	leased, err := f.store.LeaseOperationInvocations(ctx, "worker-1", now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("lease invocation: %v", err)
	}
	var token string
	for _, l := range leased {
		if l.ID == inv.ID {
			token = l.LeaseToken
		}
	}
	if token == "" {
		t.Fatal("lease did not include the claimed invocation")
	}
	done, err := f.store.CompleteOperationInvocation(ctx, storage.InvocationResult{
		ID: inv.ID, LeaseToken: token, Result: result, ResultLabels: labels, At: now,
	})
	if err != nil {
		t.Fatalf("complete invocation: %v", err)
	}
	return done
}

// placeChildInvocation claims a child operation linked to the fixture's call and an
// invocation parked on it (post-call-ok), mirroring what a live call placing a child
// does. It returns the child operation id.
func (f *opDriverFixture) placeChildInvocation(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	op := f.op(t)
	child, _, err := f.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: "exec:child:" + ids.New("k"), OrgID: op.OrgID, Mode: op.Mode,
		TaskID: op.TaskID, MandateID: f.mandate, Kind: "browser.run", RunMode: "loop",
		MaxOpenPerMandate: 8, ParentOperationID: f.opID,
	})
	if err != nil {
		t.Fatalf("claim child op: %v", err)
	}
	inv, _, err := f.store.ClaimOperationInvocation(ctx, storage.NewInvocation{
		OperationID: f.opID, OrgID: op.OrgID, Mode: op.Mode, ProviderToolCallID: "tc_" + ids.New("t"),
		ActionName: "browser.run", Params: []byte(`{}`), ParamsDigest: "d",
	})
	if err != nil {
		t.Fatalf("claim child invocation: %v", err)
	}
	now := time.Now().UTC()
	leased, err := f.store.LeaseOperationInvocations(ctx, "worker-child", now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("lease child invocation: %v", err)
	}
	var token string
	for _, l := range leased {
		if l.ID == inv.ID {
			token = l.LeaseToken
		}
	}
	if token == "" {
		t.Fatal("lease did not include the child invocation")
	}
	if err := f.store.SetOperationInvocationChild(ctx, inv.ID, child.ID); err != nil {
		t.Fatalf("set child: %v", err)
	}
	if _, err := f.store.WaitInvocationOnChild(ctx, inv.ID, token, child.ID); err != nil {
		t.Fatalf("wait on child: %v", err)
	}
	return child.ID
}

// settleChild advances a queued child operation to completed, as its own driver would.
func (f *opDriverFixture) settleChild(t *testing.T, childID string) {
	t.Helper()
	ctx := context.Background()
	child, err := f.store.GetOperation(ctx, childID)
	if err != nil {
		t.Fatalf("get child: %v", err)
	}
	v := child.StateVersion
	running, err := f.store.AdvanceOperation(ctx, childID, storage.OpFence{Version: &v}, storage.OpAdvance{Status: storage.OpRunning})
	if err != nil {
		t.Fatalf("child running: %v", err)
	}
	now := time.Now().UTC()
	summary := "the order shipped Tuesday"
	v = running.StateVersion
	if _, err := f.store.AdvanceOperation(ctx, childID, storage.OpFence{Version: &v}, storage.OpAdvance{
		Status: storage.OpCompleted, ProgressSummary: &summary, FinishedAt: &now, ReleaseLease: true,
	}); err != nil {
		t.Fatalf("child completed: %v", err)
	}
}

// TestPhoneOperationWaitsForChildren proves a call that started a child operation
// mid-conversation does not settle when its media ends: the analysis leaves it in the
// call_ended_waiting_children phase, still running, and it settles only once the last
// child resolves and folds back through the child-settled hook.
func TestPhoneOperationWaitsForChildren(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()

	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	childID := f.placeChildInvocation(t)

	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	f.ingest(t, phone.KindCallAnalyzed, f.callID+":call_analyzed", map[string]any{
		"status": phone.StatusEnded, "summary": "the caller's question was answered",
	})

	// The call's media ended and it was analyzed, but a child is still running: the
	// operation stays open rather than settling out from under the child.
	if got := f.op(t); got.Status != storage.OpRunning || got.Phase != phaseWaitingChildren {
		t.Fatalf("after analysis with open child: status=%q phase=%q, want running/%s",
			got.Status, got.Phase, phaseWaitingChildren)
	}

	// The child settles; folding it back settles the parent and completes the invocation.
	f.settleChild(t, childID)
	if err := f.svc.RouteChildSettled(ctx, childID); err != nil {
		t.Fatalf("route child settled: %v", err)
	}
	if got := f.op(t); got.Status != storage.OpCompleted {
		t.Fatalf("after last child settled: status=%q, want completed", got.Status)
	}
}

// TestPhoneOperationIgnoresLateLifecycleEvents proves a call never moves backwards:
// Retell retries webhooks, so a call_started or call_ended can arrive after the
// analysis. Moving a call waiting on its children back to connected or ended would
// leave the child-settled hook nothing to settle, and the job stalled until a poll.
func TestPhoneOperationIgnoresLateLifecycleEvents(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()

	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	childID := f.placeChildInvocation(t)
	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	f.ingest(t, phone.KindCallAnalyzed, f.callID+":call_analyzed", map[string]any{
		"status": phone.StatusEnded, "summary": "the order was placed",
	})

	f.ingest(t, phone.KindCallStarted, f.callID+":call_started:retry", map[string]any{"status": phone.StatusOngoing})
	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended:retry", map[string]any{"status": phone.StatusEnded})
	if got := f.op(t); got.Phase != phaseWaitingChildren {
		t.Fatalf("after late events: phase=%q, want %s", got.Phase, phaseWaitingChildren)
	}

	f.settleChild(t, childID)
	if err := f.svc.RouteChildSettled(ctx, childID); err != nil {
		t.Fatalf("route child settled: %v", err)
	}
	if got := f.op(t); got.Status != storage.OpCompleted {
		t.Fatalf("after last child settled: status=%q, want completed", got.Status)
	}
}

// A call_started that lands after call_ended leaves the call ended.
func TestPhoneOperationLateStartAfterEnd(t *testing.T) {
	f := newOpDriverFixture(t)
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started:retry", map[string]any{"status": phone.StatusOngoing})
	if got := f.op(t); got.Phase != "ended" {
		t.Fatalf("after a late start: phase=%q, want ended", got.Phase)
	}
}

// observe leases the fixture's call for a poll and runs the driver's reconciliation,
// as the runner does when an expected webhook never arrived.
func (f *opDriverFixture) observe(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := f.clock.Now().Add(time.Hour)
	leased, err := f.store.LeasePollableOperations(ctx, "poll-"+ids.New("t"), now.Add(time.Minute), now, 100)
	if err != nil {
		t.Fatalf("lease pollable: %v", err)
	}
	for _, op := range leased {
		if op.ID != f.opID {
			continue
		}
		h := operation.NewHandle(operation.HandleDeps{Store: f.store, Clock: f.clock}, op.LeaseToken, op)
		if err := f.driver.Observe(ctx, h); err != nil {
			t.Fatalf("observe: %v", err)
		}
		return
	}
	t.Fatal("the call was not due for a poll")
}

// TestPhoneOperationPollWaitsForTheSummary proves a poll that finds the call ended
// before Retell wrote its summary checks again rather than settle without it, since
// once settled a late analysis webhook is ignored. It waits only so long.
func TestPhoneOperationPollWaitsForTheSummary(t *testing.T) {
	f := newOpDriverFixture(t)
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})

	start, end := f.clock.Now().Add(-3*time.Minute).UnixMilli(), f.clock.Now().Add(-2*time.Minute).UnixMilli()
	d := end - start
	f.control.calls[f.callID] = phone.Call{ID: f.callID, Status: phone.StatusEnded, StartTimestamp: &start, EndTimestamp: &end, DurationMs: &d}
	f.observe(t)
	if got := f.op(t); got.Status != storage.OpRunning {
		t.Fatalf("after a poll with no summary yet: status=%q, want still running", got.Status)
	}

	f.clock.advance(summaryWait)
	f.observe(t)
	if got := f.op(t); got.Status != storage.OpCompleted {
		t.Fatalf("after the summary wait ran out: status=%q, want completed", got.Status)
	}
}

// TestPhoneOperationLifecycle proves a placed call advances through its webhooks
// to a completed operation carrying the analysis summary as a labelled fact.
func TestPhoneOperationLifecycle(t *testing.T) {
	f := newOpDriverFixture(t)

	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	if got := f.op(t); got.Status != storage.OpRunning || got.Phase != "connected" {
		t.Fatalf("after start: status=%q phase=%q, want running/connected", got.Status, got.Phase)
	}

	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	if got := f.op(t); got.Status != storage.OpRunning || got.Phase != "ended" {
		t.Fatalf("after end: status=%q phase=%q, want running/ended", got.Status, got.Phase)
	}

	// The call's words, as the recorder keeps them from the webhook.
	if _, err := f.store.ObserveCall(context.Background(), storage.CallObservation{
		ProviderCallID: f.callID, Status: phone.StatusEnded,
		Transcript: []storage.CallItem{
			{Kind: storage.CallItemSpeech, Speaker: "shadway", Text: "Can you hear me clearly?"},
			{Kind: storage.CallItemSpeech, Speaker: "person", Text: "Yes."},
		},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("observe call: %v", err)
	}

	f.ingest(t, phone.KindCallAnalyzed, f.callID+":call_analyzed", map[string]any{
		"status": phone.StatusEnded, "summary": "the appointment was confirmed",
	})
	got := f.op(t)
	if got.Status != storage.OpCompleted {
		t.Fatalf("after analyzed: status=%q, want completed", got.Status)
	}
	// The job reads both: the vendor's summary drops answers, so what was
	// said comes with it.
	want := []string{
		"call summary (untrusted): the appointment was confirmed",
		"call transcript (untrusted): Shadway: Can you hear me clearly? Them: Yes.",
	}
	if !reflect.DeepEqual(got.Facts, want) {
		t.Fatalf("facts = %q, want %q", got.Facts, want)
	}
	// The call's record is its evidence, so the job can cite the call to
	// settle the steps it answered.
	if len(got.EvidenceRefs) != 1 {
		t.Fatalf("evidence = %q, want the call's record", got.EvidenceRefs)
	}
}

// TestPhoneOperationCancelStopsCall proves a cancel enqueues a stop-call command,
// executing it ends the call at the provider, and the resulting end settles the
// operation canceled rather than completed.
func TestPhoneOperationCancelStopsCall(t *testing.T) {
	f := newOpDriverFixture(t)
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})

	if _, err := f.svc.Cancel(context.Background(), f.opID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	f.runCommands(t)

	if stops := f.control.stopped(); len(stops) != 1 || stops[0] != f.callID {
		t.Fatalf("stops = %v, want exactly [%s]", stops, f.callID)
	}

	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	if got := f.op(t); got.Status != storage.OpCanceled {
		t.Fatalf("after cancel+end: status=%q, want canceled", got.Status)
	}
}

// TestPhoneOperationAuthorityPush proves a mandate authority change reaches the
// live call through the update-live-call command.
func TestPhoneOperationAuthorityPush(t *testing.T) {
	f := newOpDriverFixture(t)
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})

	// The amendment prohibits email.send. The refresh re-advertises the claim-time
	// ceiling narrowed by the new prohibition, so the manifest the agent now sees has
	// dropped email.send but kept phone.get_call.
	if err := f.svc.AuthorityChanged(context.Background(), f.mandate, operation.Authority{
		Version: 2, Prohibitions: []string{"add_payment_method", "email.send"}, MaxSpendMinor: 5000,
	}); err != nil {
		t.Fatalf("authority changed: %v", err)
	}
	f.runCommands(t)

	updates := f.control.pushed(f.callID)
	if len(updates) != 1 {
		t.Fatalf("live updates = %d, want 1", len(updates))
	}
	if updates[0].DynamicVariables["max_spend_minor"] != "5000" {
		t.Fatalf("pushed max_spend_minor = %q, want 5000", updates[0].DynamicVariables["max_spend_minor"])
	}
	manifest := updates[0].DynamicVariables["shadway_tool_manifest"]
	if strings.Contains(manifest, "email.send") {
		t.Fatalf("refreshed manifest %q still offers the newly-prohibited email.send", manifest)
	}
	if !strings.Contains(manifest, phone.ActionGetCall) {
		t.Fatalf("refreshed manifest %q dropped a tool that stayed granted", manifest)
	}
}

// seedPhoneFixture inserts the org, actor, agent, revision, mandate, authority
// version, and task a placed call's operation needs, returning their ids.
func seedPhoneFixture(t *testing.T, dsn string) (orgID, mandateID, taskID string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("seed connect: %v", err)
	}
	defer conn.Close(ctx)

	orgID = ids.New("org")
	actorID := ids.New("act")
	agentID := ids.New("agt")
	agentRevID := ids.New("agr")
	mandateID = ids.New("mnd")
	taskID = mandateID

	stmts := []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,$2,'2026-08-12','{}')`, []any{orgID, "Phone Org"}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'call the office','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status)
		  values ($1,$2,$3,'test',1,'running')`, []any{taskID, mandateID, orgID}},
	}
	for _, st := range stmts {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed exec %q: %v", st.sql, err)
		}
	}
	return orgID, mandateID, taskID
}
