package conformance

import (
	"bytes"
	"net/http"
	"testing"
)

// The webhook-endpoint lifecycle over the wire. The signing secret is the
// delicate part: returned once at creation and once at rotation, and never in a
// get or a list. Delivery itself is a later phase.

// createWebhookEndpoint creates an endpoint and returns (id, secret).
func (h *harness) createWebhookEndpoint(events ...string) (string, string) {
	h.t.Helper()
	if len(events) == 0 {
		events = []string{"mandate.status_changed"}
	}
	subscribed := make([]any, len(events))
	for i, e := range events {
		subscribed[i] = e
	}
	_, body := h.call(http.MethodPost, "/v1/webhook_endpoints", h.testSecret, map[string]any{
		"url": "https://example.com/hooks", "subscribed_events": subscribed,
	}, nil)
	var created struct {
		Endpoint struct {
			Id string `json:"id"`
		} `json:"endpoint"`
		Secret string `json:"secret"`
	}
	h.decode(body, &created)
	if created.Endpoint.Id == "" {
		h.t.Fatalf("createWebhookEndpoint returned no id (body: %s)", body)
	}
	return created.Endpoint.Id, created.Secret
}

func TestCreateWebhookEndpointConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/webhook_endpoints", h.testSecret, map[string]any{
		"url": "https://example.com/hooks", "subscribed_events": []any{"mandate.status_changed", "*"},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var created struct {
		Endpoint struct {
			Object           string   `json:"object"`
			Status           string   `json:"status"`
			SubscribedEvents []string `json:"subscribed_events"`
			Livemode         bool     `json:"livemode"`
		} `json:"endpoint"`
		Secret string `json:"secret"`
	}
	h.decode(body, &created)
	if created.Endpoint.Object != "webhook_endpoint" || created.Endpoint.Status != "enabled" || created.Endpoint.Livemode {
		t.Errorf("endpoint = %+v, want an enabled live=false endpoint", created.Endpoint)
	}
	if len(created.Endpoint.SubscribedEvents) != 2 {
		t.Errorf("subscribed_events = %v, want the two requested", created.Endpoint.SubscribedEvents)
	}
	// The secret is shown exactly here, and must match the documented shape.
	if len(created.Secret) < len("whsec_")+32 || created.Secret[:6] != "whsec_" {
		t.Errorf("secret = %q, want a whsec_ value", created.Secret)
	}
}

func TestGetWebhookEndpointHidesSecret(t *testing.T) {
	h := newHarness(t)
	id, _ := h.createWebhookEndpoint()

	resp, body := h.call(http.MethodGet, "/v1/webhook_endpoints/"+id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	// A retrieved endpoint has no secret field at all — the schema forbids
	// additional properties, so the conformance check above already guarantees
	// it, but assert on the raw bytes too for an unmistakable signal.
	if bytes.Contains(body, []byte("whsec_")) {
		t.Error("get returned a signing secret")
	}
}

func TestUpdateWebhookEndpointConforms(t *testing.T) {
	h := newHarness(t)
	id, _ := h.createWebhookEndpoint()

	resp, body := h.call(http.MethodPatch, "/v1/webhook_endpoints/"+id, h.testSecret,
		map[string]any{"status": "disabled", "url": "https://example.com/hooks/v2"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var ep struct {
		Status string `json:"status"`
		Url    string `json:"url"`
	}
	h.decode(body, &ep)
	if ep.Status != "disabled" || ep.Url != "https://example.com/hooks/v2" {
		t.Errorf("endpoint = %+v, want disabled with the new url", ep)
	}
}

func TestRotateWebhookEndpointSecretConforms(t *testing.T) {
	h := newHarness(t)
	id, first := h.createWebhookEndpoint()

	resp, body := h.call(http.MethodPost, "/v1/webhook_endpoints/"+id+"/rotate_secret", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var rotated struct {
		Secret string `json:"secret"`
	}
	h.decode(body, &rotated)
	if rotated.Secret == "" || rotated.Secret == first {
		t.Errorf("rotated secret = %q, want a new whsec_ value distinct from the first", rotated.Secret)
	}
}

func TestDeleteWebhookEndpointConforms(t *testing.T) {
	h := newHarness(t)
	id, _ := h.createWebhookEndpoint()

	resp, body := h.call(http.MethodDelete, "/v1/webhook_endpoints/"+id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body: %s)", resp.StatusCode, body)
	}

	// After delete the endpoint is gone: a get 404s, and a second delete too.
	get, getBody := h.call(http.MethodGet, "/v1/webhook_endpoints/"+id, h.testSecret, nil, nil)
	if get.StatusCode != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404 (body: %s)", get.StatusCode, getBody)
	}
	h.assertConforms(get, getBody)
	assertErrorCode(t, getBody, "resource_missing")

	del2, _ := h.call(http.MethodDelete, "/v1/webhook_endpoints/"+id, h.testSecret, nil, nil)
	if del2.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", del2.StatusCode)
	}
}

func TestListWebhookEndpointsHidesSecret(t *testing.T) {
	h := newHarness(t)
	h.createWebhookEndpoint()

	resp, body := h.call(http.MethodGet, "/v1/webhook_endpoints", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	if bytes.Contains(body, []byte("whsec_")) {
		t.Error("list returned a signing secret")
	}
}
