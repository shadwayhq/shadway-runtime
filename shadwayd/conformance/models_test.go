package conformance

import (
	"context"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestListModelsConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/models", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var list struct {
		Data []struct {
			ID         string `json:"id"`
			Legacy     bool   `json:"legacy"`
			Credential string `json:"credential"`
			Allowed    bool   `json:"allowed"`
		} `json:"data"`
	}
	h.decode(body, &list)
	if len(list.Data) == 0 || list.Data[0].ID != "anthropic/claude-fable-5-1" || list.Data[0].Legacy {
		t.Fatalf("first model = %+v, want the first current Anthropic model", list.Data[0])
	}
	for _, m := range list.Data {
		if !m.Allowed {
			t.Errorf("%s not allowed without a policy", m.ID)
		}
	}
}

func TestGetModelPolicyConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/model_policy", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	if string(body) != `{"allowed_models":null,"customer_keys_only":false,"default_model":null,"updated_at":null}`+"\n" {
		t.Fatalf("default policy = %s", body)
	}
}

func TestUpdateModelPolicyRefusesAPIKeys(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPut, "/v1/model_policy", h.liveSecret,
		map[string]any{"default_model": nil, "allowed_models": nil, "customer_keys_only": true}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestCreateAgentOutsideAllowlistConforms(t *testing.T) {
	h := newHarness(t)
	if _, err := h.store.PutModelPolicy(context.Background(), h.orgID, "human", storage.ModelPolicy{AllowedModels: []string{"anthropic/claude-sonnet-5"}}); err != nil {
		t.Fatal(err)
	}
	resp, body := h.call(http.MethodPost, "/v1/agents", h.testSecret,
		map[string]any{"name": "Blocked", "model": "anthropic/claude-opus-5-5"}, nil)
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
	if failure.Error.Code != "invalid_parameter" || failure.Error.Param != "model" ||
		failure.Error.Message != "This workspace doesn't allow anthropic/claude-opus-5-5. An admin can allow it in Settings → Models." {
		t.Fatalf("error = %+v", failure.Error)
	}
	resp, body = h.call(http.MethodPost, "/v1/agents", h.testSecret,
		map[string]any{"name": "Allowed", "model": "anthropic/claude-sonnet-5"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("allowed model status = %d (body: %s)", resp.StatusCode, body)
	}
}
