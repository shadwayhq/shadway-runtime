package conformance

import (
	"net/http"
	"testing"
)

// Actors are read-only over the API. A machine actor is minted the first time a
// key authenticates, so by the time these tests run at least the seeded keys'
// actors exist.

func TestListActorsConforms(t *testing.T) {
	h := newHarness(t)
	// Any authenticated call mints this key's machine actor; the list then sees it.
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	resp, body := h.call(http.MethodGet, "/v1/actors", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var list struct {
		Object string `json:"object"`
		Data   []struct {
			Object string `json:"object"`
			Type   string `json:"type"`
		} `json:"data"`
	}
	h.decode(body, &list)
	if list.Object != "list" {
		t.Errorf("object = %q, want list", list.Object)
	}
	if len(list.Data) == 0 {
		t.Fatal("expected at least the machine actor minted by authentication")
	}
	if list.Data[0].Object != "actor" || list.Data[0].Type != "machine" {
		t.Errorf("actor = %+v, want a machine actor", list.Data[0])
	}
}

func TestGetActorConforms(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)
	_, listBody := h.call(http.MethodGet, "/v1/actors", h.testSecret, nil, nil)
	var list struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	h.decode(listBody, &list)
	if len(list.Data) == 0 {
		t.Fatal("no actor to fetch")
	}

	resp, body := h.call(http.MethodGet, "/v1/actors/"+list.Data[0].Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestGetUnknownActorIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/actors/act_00000000000000000000000000", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}
