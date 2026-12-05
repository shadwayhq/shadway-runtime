package conformance

import (
	"net/http"
	"testing"
)

// Events are read-only. No public path creates one until later phases, so these
// tests prove the read contract on an empty stream: the list envelope, the two
// filters' parameter plumbing, and a 404 for an unknown event. Reconstruction of
// a populated event's discriminated union is proven as a unit test in the
// handlers package, and end to end in the day-one acceptance test.

func TestListEventsConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/events", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var list struct {
		Object     string  `json:"object"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	h.decode(body, &list)
	if list.Object != "list" || list.HasMore || list.NextCursor != nil {
		t.Errorf("list = %+v, want an empty terminal page", list)
	}
}

func TestListEventsFiltersConform(t *testing.T) {
	h := newHarness(t)
	// Both filters together, exercising the type[] and mandate query parameters.
	resp, body := h.call(http.MethodGet,
		"/v1/events?type=mandate.created&type=mandate.status_changed&mandate=mnd_01K2GY1A2B3C4D5E6F7GHJKMNP",
		h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestGetUnknownEventIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/events/evt_00000000000000000000000000", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}
