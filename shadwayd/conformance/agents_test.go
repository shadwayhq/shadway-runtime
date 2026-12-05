package conformance

import (
	"net/http"
	"testing"
)

// The agent lifecycle over the wire, every response checked against the
// contract. Agents are the first resource with a mutable head over an immutable
// revision trail; the revision rule itself is a storage invariant (proven in the
// storage tests), so here we prove the HTTP contract: shape, defaults, partial
// update, and pagination.

// createAgent creates an agent through the API and returns its id, so tests that
// exercise get/update/list start from a known row without reaching into storage.
func (h *harness) createAgent(name, model string) string {
	h.t.Helper()
	_, body := h.call(http.MethodPost, "/v1/agents", h.testSecret,
		map[string]any{"name": name, "model": model}, nil)
	var created struct {
		Id string `json:"id"`
	}
	h.decode(body, &created)
	if created.Id == "" {
		h.t.Fatalf("createAgent returned no id (body: %s)", body)
	}
	return created.Id
}

func TestCreateAgentConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/agents", h.testSecret,
		map[string]any{"name": "Procurement", "model": "anthropic/claude-opus"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var agent struct {
		Object       string   `json:"object"`
		Id           string   `json:"id"`
		Instructions string   `json:"instructions"`
		Capabilities []string `json:"capabilities"`
		Status       string   `json:"status"`
		Livemode     bool     `json:"livemode"`
	}
	h.decode(body, &agent)
	if agent.Object != "agent" || agent.Id == "" {
		t.Errorf("agent = %+v, want an object=agent with an id", agent)
	}
	// The contract defaults instructions to "" and capabilities to [], and both
	// are required fields — a create without them must still read them back.
	if agent.Instructions != "" {
		t.Errorf("instructions = %q, want empty default", agent.Instructions)
	}
	if agent.Capabilities == nil {
		t.Error("capabilities must be [] on the wire, never null")
	}
	if agent.Status != "active" || agent.Livemode {
		t.Errorf("agent = %+v, want an active live=false agent", agent)
	}
}

func TestGetAgentConforms(t *testing.T) {
	h := newHarness(t)
	id := h.createAgent("Procurement", "anthropic/claude-opus")

	resp, body := h.call(http.MethodGet, "/v1/agents/"+id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var agent struct {
		Id string `json:"id"`
	}
	h.decode(body, &agent)
	if agent.Id != id {
		t.Errorf("id = %q, want %q", agent.Id, id)
	}
}

func TestGetUnknownAgentIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/agents/agt_00000000000000000000000000", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

func TestUpdateAgentConforms(t *testing.T) {
	h := newHarness(t)
	id := h.createAgent("Procurement", "anthropic/claude-opus")

	resp, body := h.call(http.MethodPatch, "/v1/agents/"+id, h.testSecret,
		map[string]any{"instructions": "Document every concession.", "status": "disabled"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var agent struct {
		Instructions string `json:"instructions"`
		Status       string `json:"status"`
	}
	h.decode(body, &agent)
	if agent.Instructions != "Document every concession." || agent.Status != "disabled" {
		t.Errorf("agent = %+v, want the updated instructions and disabled status", agent)
	}
}

func TestListAgentsConforms(t *testing.T) {
	h := newHarness(t)
	h.createAgent("First", "anthropic/claude-opus")
	h.createAgent("Second", "anthropic/claude-opus")

	resp, body := h.call(http.MethodGet, "/v1/agents?limit=1", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var list struct {
		Object     string           `json:"object"`
		Data       []map[string]any `json:"data"`
		HasMore    bool             `json:"has_more"`
		NextCursor *string          `json:"next_cursor"`
	}
	h.decode(body, &list)
	if list.Object != "list" {
		t.Errorf("object = %q, want list", list.Object)
	}
	if len(list.Data) != 1 {
		t.Fatalf("data length = %d, want 1 (limit=1)", len(list.Data))
	}
	// Two agents exist and the page holds one, so another page must be promised
	// with a cursor to resume from.
	if !list.HasMore || list.NextCursor == nil {
		t.Errorf("has_more=%v next_cursor=%v, want a further page", list.HasMore, list.NextCursor)
	}

	// The cursor resumes strictly after the first page, returning the next agent.
	resp2, body2 := h.call(http.MethodGet, "/v1/agents?limit=1&after="+*list.NextCursor, h.testSecret, nil, nil)
	h.assertConforms(resp2, body2)
	var page2 struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	h.decode(body2, &page2)
	if len(page2.Data) != 1 {
		t.Fatalf("second page length = %d, want 1", len(page2.Data))
	}
	if page2.Data[0].Id == list.Data[0]["id"] {
		t.Error("second page repeated the first page's agent")
	}
}
