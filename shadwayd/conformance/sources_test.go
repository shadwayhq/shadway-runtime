package conformance

import (
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/source"
)

// TestSourceRoutesConform proves the source reads and update match the
// contract, the built-ins appear without setup, and a mandate authority can
// name a source by kind.
func TestSourceRoutesConform(t *testing.T) {
	h := newHarness(t)
	humanID := source.HumanInstanceID(h.orgID, "test")
	agentID := h.seedGrantableAgent(t)

	t.Run("list has the built-ins", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/sources", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var page struct {
			Data []struct {
				ID     string `json:"id"`
				Kind   string `json:"kind"`
				Status string `json:"status"`
			} `json:"data"`
		}
		h.decode(body, &page)
		kinds := map[string]string{}
		for _, s := range page.Data {
			kinds[s.Kind] = s.Status
		}
		if kinds["human"] != "active" || kinds["public_web"] != "requires_action" {
			t.Errorf("built-ins = %v; want human active and public_web requires_action with no vendor", kinds)
		}
	})

	t.Run("get", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, "/v1/sources/"+humanID, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("patch narrows the ceiling and disables", func(t *testing.T) {
		resp, body := h.call(http.MethodPatch, "/v1/sources/"+humanID, h.testSecret, map[string]any{
			"status": "disabled",
			"scope":  map[string]any{"include": map[string]any{"folders": []string{"case"}}},
		}, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var got struct {
			Status string `json:"status"`
			Scope  struct {
				Include map[string][]string `json:"include"`
			} `json:"scope"`
		}
		h.decode(body, &got)
		if got.Status != "disabled" || got.Scope.Include["folders"][0] != "case" {
			t.Errorf("patched = %+v", got)
		}
	})

	t.Run("mandate authority names a source by kind", func(t *testing.T) {
		resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
			"agent":     agentID,
			"objective": "find the withdrawal policy",
			"authority": map[string]any{
				"capabilities": []string{"email.send"},
				"sources": []map[string]any{
					{"source": "human", "scope": map[string]any{"include": map[string]any{"folders": []string{"case"}}}},
					{"source": "public_web"},
				},
			},
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var mandate struct {
			ID        string `json:"id"`
			Authority struct {
				Sources []struct {
					Source string `json:"source"`
				} `json:"sources"`
			} `json:"authority"`
		}
		h.decode(body, &mandate)
		if len(mandate.Authority.Sources) != 2 {
			t.Errorf("authority sources = %+v", mandate.Authority.Sources)
		}
	})

	t.Run("unknown source is a parameter error", func(t *testing.T) {
		resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
			"agent":     agentID,
			"objective": "x",
			"authority": map[string]any{
				"capabilities": []string{"email.send"},
				"sources":      []map[string]any{{"source": "slack"}},
			},
		}, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		var problem struct {
			Error struct {
				Code  string `json:"code"`
				Param string `json:"param"`
			} `json:"error"`
		}
		h.decode(body, &problem)
		if problem.Error.Code != "invalid_parameter" || problem.Error.Param != "authority.sources[0].source" {
			t.Errorf("error = %+v", problem.Error)
		}
	})

	t.Run("another tenant cannot read it", func(t *testing.T) {
		other := newHarness(t)
		resp, body := other.call(http.MethodGet, "/v1/sources/"+humanID, other.testSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})
}
