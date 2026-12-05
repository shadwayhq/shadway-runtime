package conformance

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The happy paths for every identity operation, each response checked against
// the contract. These are the first proof the generated client will meet a real
// server that matches the spec it was generated from.

func TestGetOrganizationConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/organization", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var org struct {
		Object string `json:"object"`
		Id     string `json:"id"`
	}
	h.decode(body, &org)
	if org.Object != "organization" || org.Id != h.orgID {
		t.Errorf("organization = %+v, want id %s", org, h.orgID)
	}
}

func TestUpdateOrganizationConforms(t *testing.T) {
	h := newHarness(t)
	// Organization-wide settings span both modes, so only a live key may change them.
	resp, body := h.call(http.MethodPatch, "/v1/organization", h.liveSecret,
		map[string]any{"name": "Renamed Org"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var org struct {
		Name string `json:"name"`
	}
	h.decode(body, &org)
	if org.Name != "Renamed Org" {
		t.Errorf("name = %q, want Renamed Org", org.Name)
	}
}

func TestUpdateOrganizationEmptyBodyIsRejected(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPatch, "/v1/organization", h.testSecret,
		map[string]any{}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestCreateApiKeyConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "worker key"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var created struct {
		Secret string `json:"secret"`
		ApiKey struct {
			Object   string `json:"object"`
			Livemode bool   `json:"livemode"`
			Status   string `json:"status"`
		} `json:"api_key"`
	}
	h.decode(body, &created)
	if created.Secret == "" {
		t.Error("create must return the secret exactly once")
	}
	if created.ApiKey.Object != "api_key" || created.ApiKey.Livemode || created.ApiKey.Status != "active" {
		t.Errorf("api_key = %+v, want a live=false active api_key", created.ApiKey)
	}
}

func TestCreateLiveKeyFromTestModeIsForbidden(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "escalation", "livemode": true}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "livemode_mismatch")
}

func TestListApiKeysConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/api_keys", h.testSecret, nil, nil)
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
		t.Error("expected at least the seeded keys")
	}
}

func TestRevokeApiKeyConforms(t *testing.T) {
	h := newHarness(t)
	// Create a key to revoke, so the seeded keys stay usable.
	_, createBody := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "throwaway"}, nil)
	var created struct {
		ApiKey struct {
			Id string `json:"id"`
		} `json:"api_key"`
	}
	h.decode(createBody, &created)

	resp, body := h.call(http.MethodPost, "/v1/api_keys/"+created.ApiKey.Id+"/revoke", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var key struct {
		Id        string  `json:"id"`
		Status    string  `json:"status"`
		RevokedAt *string `json:"revoked_at"`
	}
	h.decode(body, &key)
	if key.Status != "revoked" {
		t.Errorf("status = %q, want revoked", key.Status)
	}
	if key.RevokedAt == nil {
		t.Fatal("revoked_at is nil, want timestamp")
	}

	// Revocation is idempotent: a second request returns the unchanged key.
	resp2, body2 := h.call(http.MethodPost, "/v1/api_keys/"+created.ApiKey.Id+"/revoke", h.testSecret, nil, nil)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second revoke status = %d, want 200 (body: %s)", resp2.StatusCode, body2)
	}
	h.assertConforms(resp2, body2)

	var key2 struct {
		Id        string  `json:"id"`
		Status    string  `json:"status"`
		RevokedAt *string `json:"revoked_at"`
	}
	h.decode(body2, &key2)
	if key2.Id != key.Id || key2.Status != key.Status || key2.RevokedAt == nil || *key2.RevokedAt != *key.RevokedAt {
		t.Errorf("second revoke changed key: first = %+v, second = %+v", key, key2)
	}
}

// Authentication failures must also be contract-shaped error envelopes.
func TestMissingAuthConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/organization", "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "authentication_required")
}

// The idempotency middleware, end to end: the same key replays the first result
// without creating a second key; a different request under the same key is
// rejected.
func TestIdempotentCreateReplays(t *testing.T) {
	h := newHarness(t)
	hdr := map[string]string{"Idempotency-Key": "conf-create-1"}

	first, firstBody := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "idem key"}, hdr)
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first status = %d, want 201 (body: %s)", first.StatusCode, firstBody)
	}
	var firstKey struct {
		ApiKey struct {
			Id string `json:"id"`
		} `json:"api_key"`
	}
	h.decode(firstBody, &firstKey)

	second, secondBody := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "idem key"}, hdr)
	if second.StatusCode != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201 (body: %s)", second.StatusCode, secondBody)
	}
	if second.Header.Get("Idempotent-Replayed") != "true" {
		t.Error("replay must be marked Idempotent-Replayed")
	}
	var secondKey struct {
		ApiKey struct {
			Id string `json:"id"`
		} `json:"api_key"`
	}
	h.decode(secondBody, &secondKey)
	if firstKey.ApiKey.Id != secondKey.ApiKey.Id {
		t.Errorf("replay returned a different key: %s vs %s", firstKey.ApiKey.Id, secondKey.ApiKey.Id)
	}

	clash, clashBody := h.call(http.MethodPost, "/v1/api_keys", h.testSecret,
		map[string]any{"name": "different"}, hdr)
	if clash.StatusCode != http.StatusConflict {
		t.Fatalf("reused-key status = %d, want 409 (body: %s)", clash.StatusCode, clashBody)
	}
	h.assertConforms(clash, clashBody)
	assertErrorCode(t, clashBody, "idempotency_key_reused")
}

func assertErrorCode(t *testing.T, body []byte, wantCode string) {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("error body not an envelope: %v (body: %s)", err, body)
	}
	if env.Error.Code != wantCode {
		t.Errorf("error code = %q, want %q", env.Error.Code, wantCode)
	}
}

// assertErrorParam asserts the error envelope names the offending request field, so
// a caller can fix the exact parameter that was wrong.
func assertErrorParam(t *testing.T, body []byte, wantParam string) {
	t.Helper()
	var env struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("error body not an envelope: %v (body: %s)", err, body)
	}
	if env.Error.Param != wantParam {
		t.Errorf("error param = %q, want %q", env.Error.Param, wantParam)
	}
}
