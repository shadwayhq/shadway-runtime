package conformance

import (
	"context"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// The operation read surface and the need-answer command over the wire, every
// response checked against the contract. The fold behavior itself is a storage and
// operation-service invariant proven in those packages; here we prove the HTTP
// contract: shape, the curated projection that never leaks execution internals,
// pagination, and that a person's answer resolves the need.

// seedOperation inserts one operation straight through storage and returns its id,
// so a read test starts from a known row without a running driver.
func (h *harness) seedOperation(mode, objective string) string {
	h.t.Helper()
	op, _, err := h.store.ClaimOperation(context.Background(), storage.NewOperation{
		ExecutionKey:     "exec:" + ids.New("t") + ":0:0",
		OrgID:            h.orgID,
		Mode:             mode,
		Kind:             "phone.call",
		RunMode:          storage.RunModeEvent,
		Objective:        objective,
		AuthorityVersion: "1",
	})
	if err != nil {
		h.t.Fatalf("seed operation: %v", err)
	}
	return op.ID
}

// raiseNeed opens one pending, non-parking need on an operation and returns its id.
func (h *harness) raiseNeed(operationID, kind, question string) string {
	h.t.Helper()
	need, err := h.store.RaiseInvocationNeed(context.Background(), storage.InvocationNeed{
		OperationID: operationID, Kind: kind, Question: question,
	})
	if err != nil {
		h.t.Fatalf("raise need: %v", err)
	}
	return need.ID
}

func TestListOperationsConforms(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")

	resp, body := h.call(http.MethodGet, "/v1/operations", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var page struct {
		Object  string `json:"object"`
		HasMore bool   `json:"has_more"`
		Data    []struct {
			Object   string `json:"object"`
			Id       string `json:"id"`
			Kind     string `json:"kind"`
			Status   string `json:"status"`
			Livemode bool   `json:"livemode"`
		} `json:"data"`
	}
	h.decode(body, &page)
	if page.Object != "list" {
		t.Errorf("object = %q, want list", page.Object)
	}
	if len(page.Data) == 0 {
		t.Fatalf("data is empty, want the seeded operation")
	}
	got := page.Data[0]
	if got.Object != "operation" || got.Id != id {
		t.Errorf("first row = %+v, want object=operation id=%q", got, id)
	}
	if got.Status != "queued" || got.Livemode {
		t.Errorf("row = %+v, want a queued live=false operation", got)
	}
}

func TestGetOperationConforms(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")

	resp, body := h.call(http.MethodGet, "/v1/operations/"+id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var op struct {
		Object    string `json:"object"`
		Id        string `json:"id"`
		Objective string `json:"objective"`
	}
	h.decode(body, &op)
	if op.Object != "operation" || op.Id != id {
		t.Errorf("operation = %+v, want object=operation id=%q", op, id)
	}
	if op.Objective != "confirm the delivery date" {
		t.Errorf("objective = %q, want the seeded objective", op.Objective)
	}
}

func TestGetUnknownOperationIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/operations/op_00000000000000000000000000", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

// TestGetForeignOperationIsNotFound proves a live-mode key cannot read a test-mode
// operation: the tenancy boundary reads as absence, not as a different error.
func TestGetForeignOperationIsNotFound(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")

	resp, body := h.call(http.MethodGet, "/v1/operations/"+id, h.liveSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-mode read status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

func TestListOperationInvocationsConforms(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")

	resp, body := h.call(http.MethodGet, "/v1/operations/"+id+"/invocations", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var page struct {
		Object string        `json:"object"`
		Data   []interface{} `json:"data"`
	}
	h.decode(body, &page)
	if page.Object != "list" {
		t.Errorf("object = %q, want list", page.Object)
	}
	if page.Data == nil {
		t.Error("data must be [] on the wire, never null")
	}
}

func TestListOperationNeedsConforms(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")
	needID := h.raiseNeed(id, "approval", "approve email.send")

	resp, body := h.call(http.MethodGet, "/v1/operations/"+id+"/needs", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var page struct {
		Data []struct {
			Object string `json:"object"`
			Id     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	h.decode(body, &page)
	if len(page.Data) == 0 {
		t.Fatalf("data is empty, want the raised need")
	}
	got := page.Data[0]
	if got.Object != "operation_need" || got.Id != needID || got.Status != "pending" {
		t.Errorf("need = %+v, want a pending operation_need with id %q", got, needID)
	}
}

func TestAnswerOperationNeedConforms(t *testing.T) {
	h := newHarness(t)
	id := h.seedOperation("test", "confirm the delivery date")
	needID := h.raiseNeed(id, "approval", "approve email.send")

	resp, body := h.call(http.MethodPost, "/v1/needs/"+needID+"/answer", h.testSecret,
		map[string]any{"approve": true}, map[string]string{"Idempotency-Key": "idem-answer-0001"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var need struct {
		Object string `json:"object"`
		Id     string `json:"id"`
		Status string `json:"status"`
	}
	h.decode(body, &need)
	if need.Object != "operation_need" || need.Id != needID {
		t.Errorf("need = %+v, want operation_need id=%q", need, needID)
	}
	if need.Status != "answered" {
		t.Errorf("status = %q, want answered", need.Status)
	}
}
