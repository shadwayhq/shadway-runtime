package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeRequestInputGate stands in for the phone binding on the input surface.
type fakeRequestInputGate struct {
	verifyErr  error
	op         storage.Operation
	resolveErr error
}

func (g *fakeRequestInputGate) VerifyRequestInput(context.Context, http.Header, []byte, time.Time) error {
	return g.verifyErr
}

func (g *fakeRequestInputGate) ResolveRequestInputOperation(context.Context, phone.RequestInputRequest) (storage.Operation, error) {
	return g.op, g.resolveErr
}

// fakeNeedOpener records the input need the handler opens and returns a scripted
// outcome, so the handler is tested without a database.
type fakeNeedOpener struct {
	need storage.OperationNeed
	err  error

	got storage.InvocationNeed
}

func (o *fakeNeedOpener) RaiseInvocationNeed(_ context.Context, n storage.InvocationNeed) (storage.OperationNeed, error) {
	o.got = n
	return o.need, o.err
}

func newTestRequestInputHandler(gate *fakeRequestInputGate, store *fakeNeedOpener) *phoneRequestInputHandler {
	return &phoneRequestInputHandler{gate: gate, store: store, clock: fakeClock{}, log: discardLogger()}
}

func postRequestInput(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ingress/phone/request_input", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const validRequestInputBody = `{"call":{"call_id":"call-1","metadata":{"shadway_operation_id":"op-1"}},"name":"shadway_request_input","tool_call_id":"tc-1","args":{"question":"What is your policy number?","field":{"name":"policy_number","kind":"text"},"expires_in_seconds":120}}`

func decodeInputResponse(t *testing.T, rec *httptest.ResponseRecorder) phone.ActionResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var resp phone.ActionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp
}

// TestRequestInputOpensNeed proves a well-formed request opens an input need against
// the correlated operation and acknowledges the caller with a pending ack.
func TestRequestInputOpensNeed(t *testing.T) {
	gate := &fakeRequestInputGate{op: storage.Operation{ID: "op-1", OrgID: "org-1"}}
	store := &fakeNeedOpener{need: storage.OperationNeed{ID: "ned-1", Kind: storage.NeedInput}}
	h := newTestRequestInputHandler(gate, store)

	resp := decodeInputResponse(t, postRequestInput(t, h, validRequestInputBody))
	if resp.Result != phone.ActionPending {
		t.Fatalf("result = %q, want pending", resp.Result)
	}
	if store.got.OperationID != "op-1" || store.got.Kind != storage.NeedInput {
		t.Fatalf("opened need = %+v, want input need on op-1", store.got)
	}
	if store.got.Question != "What is your policy number?" {
		t.Fatalf("need question = %q", store.got.Question)
	}
	if len(store.got.Fields) == 0 {
		t.Fatal("input need opened with no field schema")
	}
	if store.got.ExpiresAt == nil {
		t.Fatal("input need opened with no hold deadline")
	}
}

// TestRequestInputUnresolvedDeclines proves a request on a call with no owning
// operation is declined with a spoken line rather than failing the request.
func TestRequestInputUnresolvedDeclines(t *testing.T) {
	gate := &fakeRequestInputGate{resolveErr: storage.ErrNotFound}
	h := newTestRequestInputHandler(gate, &fakeNeedOpener{})

	resp := decodeInputResponse(t, postRequestInput(t, h, validRequestInputBody))
	if resp.Result != phone.ActionDenied || resp.Code != "unresolved" {
		t.Fatalf("got %q/%q, want denied/unresolved", resp.Result, resp.Code)
	}
}

// TestRequestInputBusyWhenNeedPending proves a second ask while one is already open
// is held off rather than racing the one-pending index.
func TestRequestInputBusyWhenNeedPending(t *testing.T) {
	gate := &fakeRequestInputGate{op: storage.Operation{ID: "op-1"}}
	store := &fakeNeedOpener{err: storage.ErrNeedPending}
	h := newTestRequestInputHandler(gate, store)

	resp := decodeInputResponse(t, postRequestInput(t, h, validRequestInputBody))
	if resp.Result != phone.ActionPending || resp.Say != inputBusySay {
		t.Fatalf("got %q say=%q, want pending/busy", resp.Result, resp.Say)
	}
}

// TestRequestInputBadSignatureRejected proves an unverified delivery is refused
// before any need is opened.
func TestRequestInputBadSignatureRejected(t *testing.T) {
	gate := &fakeRequestInputGate{verifyErr: context.DeadlineExceeded}
	store := &fakeNeedOpener{}
	h := newTestRequestInputHandler(gate, store)

	rec := postRequestInput(t, h, validRequestInputBody)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if store.got.OperationID != "" {
		t.Fatal("opened a need for an unverified delivery")
	}
}

// TestInputHoldClamp proves the agent-supplied hold window is clamped into the
// answerable range, and zero selects the default.
func TestInputHoldClamp(t *testing.T) {
	cases := []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{"zero uses default", 0, inputHoldDefault},
		{"below floor clamps up", 5, inputHoldMin},
		{"above ceiling clamps down", 100000, inputHoldMax},
		{"in range kept", 120, 120 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inputHold(tc.seconds); got != tc.want {
				t.Fatalf("inputHold(%d) = %s, want %s", tc.seconds, got, tc.want)
			}
		})
	}
}
