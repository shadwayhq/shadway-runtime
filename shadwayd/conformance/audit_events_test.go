package conformance

import (
	"net/http"
	"testing"
)

type auditEventList struct {
	Data []struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		Target struct {
			Type string  `json:"type"`
			ID   *string `json:"id"`
		} `json:"target"`
		Actor struct {
			Type       string  `json:"type"`
			APIKeyID   *string `json:"api_key_id"`
			APIKeyName *string `json:"api_key_name"`
		} `json:"actor"`
		IP        *string `json:"ip"`
		RequestID string  `json:"request_id"`
	} `json:"data"`
	HasMore bool `json:"has_more"`
}

// A change made through the API shows up in the audit log with its target
// and the key that made it, and the log only shows the caller's mode.
func TestAuditEventsRecordApiKeyCreation(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/api_keys", h.liveSecret,
		map[string]any{"name": "Audited key"}, map[string]string{"Idempotency-Key": "audit-create-1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d (body: %s)", resp.StatusCode, body)
	}
	var created struct {
		APIKey struct {
			ID string `json:"id"`
		} `json:"api_key"`
	}
	h.decode(body, &created)
	requestID := resp.Header.Get("Shadway-Request-Id")

	// A replay is served from the idempotency cache and is not a second change.
	replay, replayBody := h.call(http.MethodPost, "/v1/api_keys", h.liveSecret,
		map[string]any{"name": "Audited key"}, map[string]string{"Idempotency-Key": "audit-create-1"})
	if replay.StatusCode != http.StatusCreated {
		t.Fatalf("replay status = %d (body: %s)", replay.StatusCode, replayBody)
	}

	resp, body = h.call(http.MethodGet, "/v1/audit_events?action=api_key.", h.liveSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var list auditEventList
	h.decode(body, &list)
	if len(list.Data) != 1 {
		t.Fatalf("events = %s, want exactly one", body)
	}
	e := list.Data[0]
	if e.Action != "api_key.created" || e.Target.Type != "api_key" || e.Target.ID == nil || *e.Target.ID != created.APIKey.ID {
		t.Errorf("event = %+v, want api_key.created on %s", e, created.APIKey.ID)
	}
	if e.Actor.Type != "api_key" || e.Actor.APIKeyID == nil || e.Actor.APIKeyName == nil || *e.Actor.APIKeyName != "live key" {
		t.Errorf("actor = %+v, want the seeded live key", e.Actor)
	}
	if requestID != "" && e.RequestID != requestID {
		t.Errorf("request_id = %q, want %q", e.RequestID, requestID)
	}
	if e.IP == nil {
		t.Error("ip is null, want the loopback peer")
	}

	// The test-mode key sees only test-mode changes, and there are none.
	resp, body = h.call(http.MethodGet, "/v1/audit_events", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("test list status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	h.decode(body, &list)
	if len(list.Data) != 0 {
		t.Errorf("test mode events = %s, want none", body)
	}
}
