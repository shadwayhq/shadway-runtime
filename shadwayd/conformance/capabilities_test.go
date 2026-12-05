package conformance

import (
	"net/http"
	"testing"
)

// The capability lifecycle over the wire. A capability's typed contract lives in
// an immutable revision; the server derives execution_mode and defaults the
// safety fields. These tests prove the HTTP contract; the revision rules are
// storage invariants proven in the storage tests.

func sampleSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"payment_id": map[string]any{"type": "string"}},
		"required":             []any{"payment_id"},
	}
}

// createCapability registers a capability through the API and returns its id.
func (h *harness) createCapability(name string) string {
	h.t.Helper()
	_, body := h.call(http.MethodPost, "/v1/capabilities", h.testSecret, map[string]any{
		"name": name, "description": "Refund a captured payment.",
		"input_schema": sampleSchema(), "output_schema": sampleSchema(),
	}, nil)
	var created struct {
		Id string `json:"id"`
	}
	h.decode(body, &created)
	if created.Id == "" {
		h.t.Fatalf("createCapability returned no id (body: %s)", body)
	}
	return created.Id
}

func TestCreateCapabilityConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/capabilities", h.testSecret, map[string]any{
		"name": "billing.refund", "description": "Refund a captured payment.",
		"input_schema": sampleSchema(), "output_schema": sampleSchema(),
		"risk": "financial", "effect": "irreversible", "idempotency": "keyed",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var c struct {
		Object        string `json:"object"`
		Risk          string `json:"risk"`
		Effect        string `json:"effect"`
		Idempotency   string `json:"idempotency"`
		ExecutionMode string `json:"execution_mode"`
		BuiltIn       bool   `json:"built_in"`
		Status        string `json:"status"`
	}
	h.decode(body, &c)
	if c.Object != "capability" || c.Risk != "financial" || c.Effect != "irreversible" || c.Idempotency != "keyed" {
		t.Errorf("capability = %+v, want the declared safety fields", c)
	}
	// Nothing is connected that can run a freshly registered capability, so the
	// server must derive execution_mode=unavailable — the gate that refuses a
	// mandate needing it.
	if c.ExecutionMode != "unavailable" {
		t.Errorf("execution_mode = %q, want unavailable on registration", c.ExecutionMode)
	}
	if c.BuiltIn || c.Status != "active" {
		t.Errorf("capability = %+v, want a custom active capability", c)
	}
}

func TestCreateCapabilityAppliesSafetyDefaults(t *testing.T) {
	h := newHarness(t)
	// Omit risk/effect/verify/idempotency; the server fills conservative defaults.
	resp, body := h.call(http.MethodPost, "/v1/capabilities", h.testSecret, map[string]any{
		"name": "inventory.check", "description": "Look up stock.",
		"input_schema": sampleSchema(), "output_schema": sampleSchema(),
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var c struct {
		Risk        string `json:"risk"`
		Effect      string `json:"effect"`
		Verify      string `json:"verify"`
		Idempotency string `json:"idempotency"`
	}
	h.decode(body, &c)
	if c.Risk != "none" || c.Effect != "write" || c.Verify != "none" || c.Idempotency != "none" {
		t.Errorf("defaults = %+v, want none/write/none/none", c)
	}
}

func TestGetCapabilityConforms(t *testing.T) {
	h := newHarness(t)
	id := h.createCapability("billing.refund")

	resp, body := h.call(http.MethodGet, "/v1/capabilities/"+id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestUpdateCapabilityConforms(t *testing.T) {
	h := newHarness(t)
	id := h.createCapability("billing.refund")

	resp, body := h.call(http.MethodPatch, "/v1/capabilities/"+id, h.testSecret,
		map[string]any{"status": "disabled", "description": "Refund a captured customer payment in full."}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var c struct {
		Status      string `json:"status"`
		Description string `json:"description"`
	}
	h.decode(body, &c)
	if c.Status != "disabled" || c.Description != "Refund a captured customer payment in full." {
		t.Errorf("capability = %+v, want disabled with the new description", c)
	}
}

func TestListCapabilitiesConforms(t *testing.T) {
	h := newHarness(t)
	h.createCapability("billing.refund")

	resp, body := h.call(http.MethodGet, "/v1/capabilities", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var list struct {
		Object string `json:"object"`
		Data   []struct {
			Object string `json:"object"`
		} `json:"data"`
	}
	h.decode(body, &list)
	if list.Object != "list" {
		t.Errorf("object = %q, want list", list.Object)
	}
	if len(list.Data) == 0 {
		t.Error("expected at least the created capability")
	}
}
