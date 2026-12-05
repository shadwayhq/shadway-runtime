package conformance

import (
	"context"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestGetWorkspaceLimitsConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/workspace_limits", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var limits struct {
		Object           string  `json:"object"`
		Currency         string  `json:"currency"`
		TaskSpendMaximum *int64  `json:"task_spend_maximum"`
		MonthSpend       int64   `json:"month_spend"`
		UpdatedAt        *string `json:"updated_at"`
	}
	h.decode(body, &limits)
	if limits.Object != "workspace_limits" || limits.Currency != "usd" || limits.TaskSpendMaximum != nil ||
		limits.MonthSpend != 0 || limits.UpdatedAt != nil {
		t.Fatalf("default limits = %s", body)
	}
}

func TestUpdateWorkspaceLimitsRefusesAPIKeys(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPut, "/v1/workspace_limits", h.liveSecret, map[string]any{
		"currency": "usd", "task_spend_maximum": 5000, "monthly_spend_maximum": nil, "task_action_maximum": nil,
	}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestCreateMandateOverWorkspaceCapConforms(t *testing.T) {
	h := newHarness(t)
	task := int64(5000)
	if _, err := h.store.PutWorkspaceLimits(context.Background(), h.orgID, "human", storage.WorkspaceLimits{Currency: "usd", TaskSpendMaximum: &task}); err != nil {
		t.Fatal(err)
	}
	agentID := h.seedGrantableAgent(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "buy the thing",
		"authority": map[string]any{
			"spend": map[string]any{"maximum": map[string]any{"amount": 9000, "currency": "usd"}},
		},
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
	}
	h.decode(body, &failure)
	if failure.Error.Code != "limit_exceeded" || failure.Error.Param != "authority.spend.maximum" ||
		failure.Error.Message != "Spend above the workspace limit of $50.00 per task." {
		t.Fatalf("error = %+v", failure.Error)
	}
}
