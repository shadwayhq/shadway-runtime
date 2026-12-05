package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// discardLogger silences a handler's logs in tests.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeActionGate stands in for the phone binding: it verifies (or refuses) a
// delivery and correlates (or fails to correlate) a call to its operation.
type fakeActionGate struct {
	verifyErr  error
	op         storage.Operation
	resolveErr error
}

func (g *fakeActionGate) VerifyAction(context.Context, http.Header, []byte, time.Time) error {
	return g.verifyErr
}

func (g *fakeActionGate) ResolveActionOperation(context.Context, phone.ActionRequest) (storage.Operation, error) {
	return g.op, g.resolveErr
}

// fakeActionInvoker records the claim and hands back a scripted invocation. get
// returns the row the handler re-reads after a wake, letting a test settle the
// invocation between the claim and the read.
type fakeActionInvoker struct {
	claimed   storage.OperationInvocation
	inserted  bool
	claimErr  error
	afterWake storage.OperationInvocation
	getErr    error
	// deliveryLost simulates the async path winning the delivery claim first, so the
	// handler must not also return the result.
	deliveryLost bool

	gotClaim storage.NewInvocation
}

func (s *fakeActionInvoker) ClaimOperationInvocation(_ context.Context, n storage.NewInvocation) (storage.OperationInvocation, bool, error) {
	s.gotClaim = n
	return s.claimed, s.inserted, s.claimErr
}

func (s *fakeActionInvoker) GetOperationInvocation(context.Context, string) (storage.OperationInvocation, error) {
	return s.afterWake, s.getErr
}

func (s *fakeActionInvoker) ClaimInvocationDelivery(_ context.Context, _ string, _ time.Time) (storage.OperationInvocation, bool, error) {
	return storage.OperationInvocation{}, !s.deliveryLost, nil
}

// fakeReleaser returns a scripted declassification decision, so the handler's
// delivery logic is tested without the real gate or a model.
type fakeReleaser struct {
	dec release.Decision
	err error
}

func (r fakeReleaser) Resolve(context.Context, storage.OperationInvocation, string, bool) (release.Decision, error) {
	return r.dec, r.err
}

func released(fact map[string]any) release.Decision {
	return release.Decision{Outcome: release.OutcomeReleased, Fact: fact}
}

type fakeActionWaiter struct {
	settled bool
	kicked  bool
}

func (w *fakeActionWaiter) Kick() { w.kicked = true }

func (w *fakeActionWaiter) Await(context.Context, string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	if w.settled {
		close(ch)
	}
	return ch, func() {}
}

type fakeClock struct{}

func (fakeClock) Now() time.Time { return time.Now() }

func newTestActionHandler(gate *fakeActionGate, store *fakeActionInvoker, waiter *fakeActionWaiter, releaser actionReleaser) *phoneActionHandler {
	return &phoneActionHandler{
		gate: gate, store: store, runner: waiter, release: releaser,
		clock: fakeClock{}, log: discardLogger(), budget: 20 * time.Millisecond,
	}
}

func postAction(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ingress/phone/action", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// validActionBody is a well-formed shadway_action delivery the fakes correlate.
const validActionBody = `{"call":{"call_id":"call-1","metadata":{"shadway_operation_id":"op-1"}},"name":"shadway_action","tool_call_id":"tc-1","args":{"action":"email.search","params":{"q":"invoice"}}}`

func decodeActionResponse(t *testing.T, rec *httptest.ResponseRecorder) phone.ActionResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var resp phone.ActionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v; body %s", err, rec.Body.String())
	}
	return resp
}

// TestPhoneActionRejectsBadSignature proves a delivery that fails verification is
// refused before any parsing or correlation.
func TestPhoneActionRejectsBadSignature(t *testing.T) {
	h := newTestActionHandler(&fakeActionGate{verifyErr: errors.New("bad signature")}, &fakeActionInvoker{}, &fakeActionWaiter{}, fakeReleaser{})
	rec := postAction(t, h, validActionBody)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

// TestPhoneActionRejectsMalformedBody proves a body that does not parse as an action
// call is a bad request, not a decline the agent would voice.
func TestPhoneActionRejectsMalformedBody(t *testing.T) {
	h := newTestActionHandler(&fakeActionGate{}, &fakeActionInvoker{}, &fakeActionWaiter{}, fakeReleaser{})
	rec := postAction(t, h, `{"name":"shadway_action"`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

// TestPhoneActionDeclinesUnresolvedCall proves an action on a call with no owning
// operation is declined with a spoken line, not failed.
func TestPhoneActionDeclinesUnresolvedCall(t *testing.T) {
	h := newTestActionHandler(&fakeActionGate{resolveErr: storage.ErrNotFound}, &fakeActionInvoker{}, &fakeActionWaiter{}, fakeReleaser{})
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionDenied {
		t.Fatalf("result = %q, want denied", resp.Result)
	}
	if resp.Say == "" {
		t.Fatal("a declined action must give the agent a line to speak")
	}
}

// TestPhoneActionReleasesFact proves an action that settles within the budget returns
// the released fact as ok, and that the handler kicked the runner to drive it.
func TestPhoneActionReleasesFact(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:   storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted:  true,
		afterWake: storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationCompleted},
	}
	waiter := &fakeActionWaiter{settled: true}
	releaser := fakeReleaser{dec: released(map[string]any{"available": true})}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1", OrgID: "org-1", Mode: "live"}}, store, waiter, releaser)

	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionOK {
		t.Fatalf("result = %q, want ok", resp.Result)
	}
	if string(resp.Data) != `{"available":true}` {
		t.Fatalf("data = %s, want the released fact", resp.Data)
	}
	if !waiter.kicked {
		t.Fatal("handler must kick the runner so a just-claimed invocation runs")
	}
	if store.gotClaim.OperationID != "op-1" || store.gotClaim.ProviderToolCallID != "tc-1" {
		t.Fatalf("claim = %+v, want the resolved op and tool-call id", store.gotClaim)
	}
}

// TestPhoneActionBlockedResult proves a completed action the gate blocks returns ok
// with a can't-share line and no data, so a private result never reaches the agent.
func TestPhoneActionBlockedResult(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:   storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted:  true,
		afterWake: storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationCompleted},
	}
	releaser := fakeReleaser{dec: release.Decision{Outcome: release.OutcomeBlocked, Reason: "no_safe_projection"}}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{settled: true}, releaser)
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionOK {
		t.Fatalf("result = %q, want ok (the action succeeded)", resp.Result)
	}
	if len(resp.Data) != 0 {
		t.Fatalf("data = %s, want nothing shared for a blocked result", resp.Data)
	}
	if resp.Say == "" {
		t.Fatal("a blocked result must give the agent a line rather than an empty answer")
	}
}

// TestPhoneActionDefersToAsync proves a result needing an inference the handler will
// not run inline returns a pending ack and does not claim the delivery, so the async
// path derives and delivers it.
func TestPhoneActionDefersToAsync(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:   storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted:  true,
		afterWake: storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationCompleted},
	}
	releaser := fakeReleaser{dec: release.Decision{Outcome: release.OutcomeDeferred}}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{settled: true}, releaser)
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionPending {
		t.Fatalf("result = %q, want pending (deferred to async)", resp.Result)
	}
}

// TestPhoneActionDenied proves a denied invocation reports its stable code and a
// spoken refusal.
func TestPhoneActionDenied(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:   storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted:  true,
		afterWake: storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationDenied, ErrorCode: "out_of_bounds"},
	}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{settled: true}, fakeReleaser{})
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionDenied || resp.Code != "out_of_bounds" {
		t.Fatalf("resp = %+v, want denied/out_of_bounds", resp)
	}
	if resp.Say == "" {
		t.Fatal("a denied action must give the agent a line to speak")
	}
}

// TestPhoneActionPendingOnTimeout proves an action that has not settled within the
// budget returns a pending ack rather than holding the agent silent.
func TestPhoneActionPendingOnTimeout(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:  storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted: true,
	}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{settled: false}, fakeReleaser{})
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionPending {
		t.Fatalf("result = %q, want pending", resp.Result)
	}
	if resp.Say == "" {
		t.Fatal("a pending action must give the agent an ack to speak")
	}
}

// TestPhoneActionYieldsWhenDeliveryClaimed proves that when the async delivery path
// already claimed the delivery, the handler answers pending instead of returning the
// result a second time.
func TestPhoneActionYieldsWhenDeliveryClaimed(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:      storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationQueued, ParamsDigest: digestOf(t, validActionBody)},
		inserted:     true,
		afterWake:    storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationCompleted},
		deliveryLost: true,
	}
	releaser := fakeReleaser{dec: released(map[string]any{"available": true})}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{settled: true}, releaser)
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionPending {
		t.Fatalf("result = %q, want pending (async path owns delivery)", resp.Result)
	}
	if len(resp.Data) != 0 {
		t.Fatalf("data = %s, want nothing returned when the async path delivers", resp.Data)
	}
}

// TestPhoneActionReplayReturnsStoredOutcome proves a redelivery of a tool call that
// was already delivered replays the stored released fact without re-deriving or
// re-claiming.
func TestPhoneActionReplayReturnsStoredOutcome(t *testing.T) {
	delivered := time.Now()
	store := &fakeActionInvoker{
		claimed: storage.OperationInvocation{
			ID: "inv-1", Status: storage.InvocationCompleted,
			Released: []byte(`{"available":true}`), DeliveredAt: &delivered,
			ParamsDigest: digestOf(t, validActionBody),
		},
		inserted: false,
	}
	waiter := &fakeActionWaiter{}
	// A releaser that would panic proves the replay path never calls it.
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, waiter, fakeReleaser{err: errors.New("must not resolve on replay")})
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionOK || string(resp.Data) != `{"available":true}` {
		t.Fatalf("resp = %+v, want the stored released fact", resp)
	}
	if waiter.kicked {
		t.Fatal("a terminal replay must not kick the runner")
	}
}

// TestPhoneActionDigestMismatch proves a tool-call id reused with different params is
// refused as an integrity failure.
func TestPhoneActionDigestMismatch(t *testing.T) {
	store := &fakeActionInvoker{
		claimed:  storage.OperationInvocation{ID: "inv-1", Status: storage.InvocationCompleted, ParamsDigest: "a-different-digest"},
		inserted: false,
	}
	h := newTestActionHandler(&fakeActionGate{op: storage.Operation{ID: "op-1"}}, store, &fakeActionWaiter{}, fakeReleaser{})
	resp := decodeActionResponse(t, postAction(t, h, validActionBody))
	if resp.Result != phone.ActionDenied || resp.Code != "params_mismatch" {
		t.Fatalf("resp = %+v, want denied/params_mismatch", resp)
	}
}

// digestOf parses the body the same way the handler does so a test's claimed row
// carries the digest the handler will compare against.
func digestOf(t *testing.T, body string) string {
	t.Helper()
	call, err := phone.ParseActionCall([]byte(body))
	if err != nil {
		t.Fatalf("digestOf parse: %v", err)
	}
	return call.ParamsDigest
}
