package conformance

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestApprovalLifecycleConformsAndIsModeIsolated(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)
	_, mandateBody := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "send the approved quote",
	}, nil)
	var mandate struct {
		Id string `json:"id"`
	}
	h.decode(mandateBody, &mandate)
	if mandate.Id == "" {
		t.Fatalf("mandate response has no id: %s", mandateBody)
	}

	now := time.Now().UTC()
	if err := runtimeadapt.NewApprovalNotifier(h.store).Notify(context.Background(), shadway.Notification{
		IdempotencyKey: "approval:" + mandate.Id + ":0:0",
		Body:           "Approve sending this exact quote?",
		Meta: map[string]string{
			"task_id": mandate.Id, "workflow_id": mandate.Id, "resume_topic": "approval:" + mandate.Id + ":0:0",
			"action":        `{"capability":"email.send","arguments":{"to":"buyer@example.com"},"consequence":"Send the approved quote."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  now.Format(time.RFC3339Nano),
			"expires_at":    now.Add(time.Hour).Format(time.RFC3339Nano),
		},
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := h.store.ListApprovals(
		context.Background(), h.orgID, "test", storage.ApprovalFilter{}, 10, nil, nil,
	)
	if err != nil || len(rows) != 1 {
		t.Fatalf("seeded approvals = %d, %v", len(rows), err)
	}
	approvalID := rows[0].ID

	get, getBody := h.call(http.MethodGet, "/v1/approvals/"+approvalID, h.testSecret, nil, nil)
	if get.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d (body: %s)", get.StatusCode, getBody)
	}
	h.assertConforms(get, getBody)

	foreign, foreignBody := h.call(http.MethodGet, "/v1/approvals/"+approvalID, h.liveSecret, nil, nil)
	if foreign.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-mode get status = %d, want 404 (body: %s)", foreign.StatusCode, foreignBody)
	}
	h.assertConforms(foreign, foreignBody)

	list, listBody := h.call(
		http.MethodGet,
		"/v1/approvals?status=pending&mandate="+mandate.Id,
		h.testSecret,
		nil,
		nil,
	)
	if list.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d (body: %s)", list.StatusCode, listBody)
	}
	h.assertConforms(list, listBody)

	expand, expandBody := h.call(
		http.MethodGet,
		"/v1/mandates/"+mandate.Id+"?expand=current_approval",
		h.testSecret,
		nil,
		nil,
	)
	if expand.StatusCode != http.StatusOK {
		t.Fatalf("expanded mandate status = %d (body: %s)", expand.StatusCode, expandBody)
	}
	h.assertConforms(expand, expandBody)
	var expanded struct {
		CurrentApproval struct {
			Id string `json:"id"`
		} `json:"current_approval"`
	}
	h.decode(expandBody, &expanded)
	if expanded.CurrentApproval.Id != approvalID {
		t.Fatalf("expanded approval = %q, want %q", expanded.CurrentApproval.Id, approvalID)
	}

	approve, approveBody := h.call(
		http.MethodPost,
		"/v1/approvals/"+approvalID+"/approve",
		h.testSecret,
		map[string]any{"reason": "Operator verified.", "inputs": map[string]string{"otp": "123456"}},
		map[string]string{"Idempotency-Key": "approve-" + approvalID},
	)
	if approve.StatusCode != http.StatusOK {
		t.Fatalf("approve status = %d (body: %s)", approve.StatusCode, approveBody)
	}
	h.assertConforms(approve, approveBody)
	if h.waker.calls != 1 || h.waker.signal.InputRef != approvalID || h.waker.signal.Data != nil {
		t.Fatalf("approval wake = %+v, calls = %d", h.waker.signal, h.waker.calls)
	}
	if bytes.Contains(approveBody, []byte("123456")) {
		t.Fatal("approval response exposed ephemeral input")
	}

	replay, replayBody := h.call(
		http.MethodPost,
		"/v1/approvals/"+approvalID+"/approve",
		h.testSecret,
		map[string]any{"reason": "Operator verified.", "inputs": map[string]string{"otp": "123456"}},
		map[string]string{"Idempotency-Key": "approve-" + approvalID},
	)
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %d (body: %s)", replay.StatusCode, replayBody)
	}
	h.assertConforms(replay, replayBody)
	if h.waker.calls != 1 {
		t.Fatalf("wake calls after replay = %d, want 1", h.waker.calls)
	}

	conflict, conflictBody := h.call(
		http.MethodPost,
		"/v1/approvals/"+approvalID+"/reject",
		h.testSecret,
		map[string]any{"reason": "Changed mind."},
		map[string]string{"Idempotency-Key": "reject-" + approvalID},
	)
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409 (body: %s)", conflict.StatusCode, conflictBody)
	}
	h.assertConforms(conflict, conflictBody)
}
