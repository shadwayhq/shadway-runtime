package conformance

import (
	"net/http"
	"testing"
)

// The protected-data surface is write-only: a value goes in, and every read-back
// path returns masked metadata or an audit trail, never the value. These tests
// drive the full capture → inventory → consent → audit → erase lifecycle and
// validate each response against the contract.

func TestProtectedValueLifecycleConforms(t *testing.T) {
	h := newHarness(t)
	// Authenticating first mints the key's machine actor; capture then resolves
	// that actor to a subject and files the value under it.
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	capture := map[string]any{
		"slot":  "identity.ssn",
		"kind":  "ssn",
		"value": "123-45-6789",
		"save":  "durable",
	}
	resp, body := h.call(http.MethodPost, "/v1/protected/values", h.testSecret, capture, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("capture status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var value struct {
		Id       string `json:"id"`
		Slot     string `json:"slot"`
		Kind     string `json:"kind"`
		Exposure string `json:"exposure"`
	}
	h.decode(body, &value)
	if value.Slot != "identity.ssn" || value.Kind != "ssn" {
		t.Fatalf("captured value = %+v, want slot identity.ssn kind ssn", value)
	}
	// The response is masked metadata only: no value field is defined by the
	// contract, so a leaked plaintext would fail assertConforms above.
	if value.Id == "" {
		t.Fatal("capture returned no id")
	}

	// The value now shows up in the masked inventory.
	resp, body = h.call(http.MethodGet, "/v1/protected/values", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("inventory status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var inventory struct {
		Data []struct {
			Id   string `json:"id"`
			Slot string `json:"slot"`
		} `json:"data"`
	}
	h.decode(body, &inventory)
	if !hasSlot(inventory.Data, value.Id) {
		t.Fatalf("captured value %q absent from inventory %+v", value.Id, inventory.Data)
	}

	// Retrieve-by-id returns the same masked metadata, never the value.
	resp, body = h.call(http.MethodGet, "/v1/protected/values/"+value.Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("retrieve status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var got struct {
		Id   string `json:"id"`
		Slot string `json:"slot"`
	}
	h.decode(body, &got)
	if got.Id != value.Id || got.Slot != "identity.ssn" {
		t.Fatalf("retrieved value = %+v, want id %s slot identity.ssn", got, value.Id)
	}

	// The audit trail reads back the lifecycle, never the value.
	resp, body = h.call(http.MethodGet, "/v1/protected/values/"+value.Id+"/access", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("access status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	// Deleting crypto-erases it and is idempotent: a second delete still succeeds.
	resp, body = h.call(http.MethodDelete, "/v1/protected/values/"+value.Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204 (body: %s)", resp.StatusCode, body)
	}
	resp, body = h.call(http.MethodDelete, "/v1/protected/values/"+value.Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("second delete status = %d, want 204 (body: %s)", resp.StatusCode, body)
	}
}

func TestProtectedConsentRuleLifecycleConforms(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	// A consent rule references a slot the caller holds, so a value must exist first.
	capture := map[string]any{
		"slot":  "insurance.aetna.member_id",
		"kind":  "insurance_member_id",
		"value": "W123456789",
	}
	resp, body := h.call(http.MethodPost, "/v1/protected/values", h.testSecret, capture, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("capture status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}

	rule := map[string]any{
		"slot":        "insurance.aetna.member_id",
		"sink":        "api_field",
		"destination": "aetna.com",
		"projection":  "last4",
	}
	resp, body = h.call(http.MethodPost, "/v1/protected/consent_rules", h.testSecret, rule, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create rule status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var created struct {
		Id          string `json:"id"`
		Slot        string `json:"slot"`
		Destination string `json:"destination"`
		Projection  string `json:"projection"`
	}
	h.decode(body, &created)
	if created.Id == "" || created.Destination != "aetna.com" || created.Projection != "last4" {
		t.Fatalf("created rule = %+v", created)
	}

	resp, body = h.call(http.MethodGet, "/v1/protected/consent_rules", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list rules status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var rules struct {
		Data []struct {
			Id string `json:"id"`
		} `json:"data"`
	}
	h.decode(body, &rules)
	if !hasRule(rules.Data, created.Id) {
		t.Fatalf("created rule %q absent from list %+v", created.Id, rules.Data)
	}

	// Revoking stops auto-authorization and is idempotent.
	resp, body = h.call(http.MethodDelete, "/v1/protected/consent_rules/"+created.Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204 (body: %s)", resp.StatusCode, body)
	}
}

func TestProtectedInventoryPaginationConforms(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	for _, slot := range []string{"identity.ssn", "identity.gov_id"} {
		kind := "ssn"
		if slot == "identity.gov_id" {
			kind = "gov_id"
		}
		resp, body := h.call(http.MethodPost, "/v1/protected/values", h.testSecret, map[string]any{
			"slot": slot, "kind": kind, "value": "secret-" + slot,
		}, nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("capture %s status = %d (body: %s)", slot, resp.StatusCode, body)
		}
	}

	// A single-item page must report more to come and hand back a cursor.
	resp, body := h.call(http.MethodGet, "/v1/protected/values?limit=1", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first page status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var first struct {
		Data       []struct{ Id string } `json:"data"`
		HasMore    bool                  `json:"has_more"`
		NextCursor *string               `json:"next_cursor"`
	}
	h.decode(body, &first)
	if len(first.Data) != 1 || !first.HasMore || first.NextCursor == nil {
		t.Fatalf("first page = %+v, want one item, has_more true, a cursor", first)
	}

	// Resuming after that cursor returns the other value and ends the listing.
	resp, body = h.call(http.MethodGet, "/v1/protected/values?limit=1&after="+*first.NextCursor, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second page status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var second struct {
		Data       []struct{ Id string } `json:"data"`
		HasMore    bool                  `json:"has_more"`
		NextCursor *string               `json:"next_cursor"`
	}
	h.decode(body, &second)
	if len(second.Data) != 1 || second.HasMore || second.NextCursor != nil {
		t.Fatalf("second page = %+v, want one item, has_more false, no cursor", second)
	}
	if second.Data[0].Id == first.Data[0].Id {
		t.Fatal("the second page repeated the first page's value")
	}
}

func TestProtectedCaptureRejectsBadSlotConforms(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	capture := map[string]any{
		"slot":  "Not A Slot",
		"kind":  "ssn",
		"value": "123-45-6789",
	}
	resp, body := h.call(http.MethodPost, "/v1/protected/values", h.testSecret, capture, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	// The slot pattern is part of the contract, so request validation rejects
	// the body before the handler runs.
	assertErrorCode(t, body, "invalid_request")
}

// A well-formed id the caller does not own must read as missing, never confirmed.
// The store scopes the lookup by tenant, so a value in another org is a 404 too.
func TestProtectedValueRetrieveMissingConforms(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)

	resp, body := h.call(http.MethodGet, "/v1/protected/values/prv_0000000000000000000000AAAA", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

func hasSlot(data []struct {
	Id   string `json:"id"`
	Slot string `json:"slot"`
}, id string) bool {
	for _, d := range data {
		if d.Id == id {
			return true
		}
	}
	return false
}

func hasRule(data []struct {
	Id string `json:"id"`
}, id string) bool {
	for _, d := range data {
		if d.Id == id {
			return true
		}
	}
	return false
}
