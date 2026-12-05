package conformance

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestListConnectorsConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/connectors", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var list struct {
		Data []struct {
			ID           string `json:"id"`
			Domain       string `json:"domain"`
			Status       string `json:"status"`
			Availability struct {
				State  string  `json:"state"`
				Reason *string `json:"reason"`
			} `json:"availability"`
		} `json:"data"`
	}
	h.decode(body, &list)
	states := map[string]string{}
	for _, c := range list.Data {
		states[c.ID] = c.Availability.State
		if c.Domain == "" {
			t.Errorf("%s has no logo domain", c.ID)
		}
		if c.Availability.State == "not_configured" && (c.Availability.Reason == nil || *c.Availability.Reason == "") {
			t.Errorf("%s is not configured without a reason", c.ID)
		}
	}
	want := map[string]string{
		"microsoft_excel": "available", "microsoft_outlook": "available", "google_sheets": "not_configured",
		"procore": "coming_soon", "slack": "coming_soon",
	}
	for id, state := range want {
		if states[id] != state {
			t.Errorf("%s = %q, want %q", id, states[id], state)
		}
	}
	if _, ok := states["microsoft_teams"]; ok {
		t.Error("Teams is out of scope")
	}
}

func TestGetConnectorConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/connectors/microsoft_sharepoint", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	if !strings.Contains(string(body), `"admin_consent":true`) || !strings.Contains(string(body), "Files.ReadWrite.All") {
		t.Fatalf("connector = %s", body)
	}
	resp, body = h.call(http.MethodGet, "/v1/connectors/no_such_app", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing app status = %d", resp.StatusCode)
	}
	h.assertConforms(resp, body)
}

func TestRequestComingSoonConnector(t *testing.T) {
	h := newHarness(t)
	params := map[string]any{"intended_use": "Sync RFIs into our tracker"}
	resp, body := h.call(http.MethodPost, "/v1/connectors/procore/requests", h.testSecret, params, map[string]string{"Idempotency-Key": "req-procore-1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	resp, body = h.call(http.MethodGet, "/v1/connectors/procore", h.testSecret, nil, nil)
	if !strings.Contains(string(body), `"requested":1`) {
		t.Fatalf("request not counted: %s", body)
	}
	h.assertConforms(resp, body)
	resp, body = h.call(http.MethodPost, "/v1/connectors/microsoft_excel/requests", h.testSecret, params, map[string]string{"Idempotency-Key": "req-excel-1"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("requesting an available app = %d (body: %s)", resp.StatusCode, body)
	}
}

func TestConnectionsNeedAPerson(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/connections", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"data":[]`) {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	resp, body = h.call(http.MethodPost, "/v1/connections", h.testSecret, map[string]any{"connector": "microsoft_excel"}, map[string]string{"Idempotency-Key": "conn-1-key"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an API key cannot connect an account: %d %s", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	resp, body = h.call(http.MethodGet, "/v1/connections/con_missing", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing connection = %d", resp.StatusCode)
	}
	h.assertConforms(resp, body)
}

func TestOAuthCallbackNeedsNoKeyAndRejectsForgedState(t *testing.T) {
	h := newHarness(t)
	q := url.Values{"state": {"forged.state"}, "code": {"abc"}}
	resp, _ := h.call(http.MethodGet, "/v1/connections/oauth/callback?"+q.Encode(), "", nil, nil)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "https://app.test/connected?") || !strings.Contains(loc, "status=failed") || !strings.Contains(loc, "reason=invalid_state") {
		t.Fatalf("location = %q", loc)
	}
}
