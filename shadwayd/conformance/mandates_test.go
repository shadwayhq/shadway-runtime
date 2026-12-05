package conformance

import (
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// seedGrantableAgent registers a capability and an agent that grants it, returning
// the agent id — the prerequisites a mandate needs, all through the public API.
func (h *harness) seedGrantableAgent(t *testing.T) string {
	t.Helper()
	resp, body := h.call(http.MethodPost, "/v1/capabilities", h.testSecret, map[string]any{
		"name": "email.send", "description": "Send an email.",
		"input_schema": sampleSchema(), "output_schema": sampleSchema(),
		"risk": "communications", "effect": "write", "idempotency": "keyed",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed capability: status %d (body: %s)", resp.StatusCode, body)
	}
	_, body = h.call(http.MethodPost, "/v1/agents", h.testSecret, map[string]any{
		"name": "Collector", "model": "anthropic/claude-opus", "capabilities": []string{"email.send"},
	}, nil)
	var agent struct {
		Id string `json:"id"`
	}
	h.decode(body, &agent)
	if agent.Id == "" {
		t.Fatalf("seed agent returned no id (body: %s)", body)
	}
	return agent.Id
}

func TestCreateMandateConforms(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)

	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent":     agentID,
		"objective": "collect the outstanding invoice",
		"guidance":  []string{"Be firm but polite."},
		"authority": map[string]any{
			"capabilities": []string{"email.send"},
			"spend":        map[string]any{"maximum": map[string]any{"amount": 5000, "currency": "usd"}},
		},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	var mandate struct {
		Object    string `json:"object"`
		Id        string `json:"id"`
		Status    string `json:"status"`
		Objective string `json:"objective"`
		Agent     string `json:"agent"`
	}
	h.decode(body, &mandate)
	if mandate.Object != "mandate" || mandate.Id == "" {
		t.Errorf("mandate = %+v, want an object=mandate with an id", mandate)
	}
	if mandate.Status != "created" {
		t.Errorf("status = %q, want created", mandate.Status)
	}
	if mandate.Agent != agentID {
		t.Errorf("agent = %q, want %q", mandate.Agent, agentID)
	}

	// The mandate reads back, and its birth event is on the public stream.
	getResp, getBody := h.call(http.MethodGet, "/v1/mandates/"+mandate.Id, h.testSecret, nil, nil)
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d, want 200 (body: %s)", getResp.StatusCode, getBody)
	}
	h.assertConforms(getResp, getBody)

	evResp, evBody := h.call(http.MethodGet, "/v1/mandates/"+mandate.Id+"/events", h.testSecret, nil, nil)
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("events status = %d, want 200 (body: %s)", evResp.StatusCode, evBody)
	}
	h.assertConforms(evResp, evBody)
	var events struct {
		Data []struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	h.decode(evBody, &events)
	if len(events.Data) == 0 || events.Data[0].Type != "mandate.created" {
		t.Errorf("events = %+v, want a leading mandate.created", events.Data)
	}
}

func TestCreateMandateUnknownAgentIsRejected(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": "agt_00000000000000000000000000", "objective": "x",
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorParam(t, body, "agent")
}

func TestListMandatesConforms(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)
	h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "one",
	}, nil)

	resp, body := h.call(http.MethodGet, "/v1/mandates", h.testSecret, nil, nil)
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
	if len(list.Data) == 0 || list.Data[0].Object != "mandate" {
		t.Fatalf("expected at least one mandate in the list (body: %s)", body)
	}
}

func TestGetUnknownMandateIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodGet, "/v1/mandates/mnd_00000000000000000000000000", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

func TestMandateLifecycleCommandsConform(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "finish the work",
	}, map[string]string{"Idempotency-Key": "lifecycle-create"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	var created struct {
		Id string `json:"id"`
	}
	h.decode(body, &created)
	if err := h.store.UpdateMandateStatus(resp.Request.Context(), created.Id, storage.StatusUpdate{Status: "working"}); err != nil {
		t.Fatalf("seed working status: %v", err)
	}

	pause, pauseBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/pause", h.testSecret,
		map[string]any{"reason": "operator review"}, map[string]string{"Idempotency-Key": "lifecycle-pause"})
	if pause.StatusCode != http.StatusOK {
		t.Fatalf("pause status = %d, want 200 (body: %s)", pause.StatusCode, pauseBody)
	}
	h.assertConforms(pause, pauseBody)
	var paused struct {
		Status       string `json:"status"`
		CurrentState struct {
			Summary string `json:"summary"`
		} `json:"current_state"`
	}
	h.decode(pauseBody, &paused)
	if paused.Status != "working" || paused.CurrentState.Summary != "Pause requested: operator review" {
		t.Errorf("pause response = %+v", paused)
	}
	if err := h.store.UpdateMandateStatus(pause.Request.Context(), created.Id, storage.StatusUpdate{Status: "paused"}); err != nil {
		t.Fatalf("seed paused status: %v", err)
	}

	resume, resumeBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/resume", h.testSecret,
		map[string]any{"reason": "review complete"}, map[string]string{"Idempotency-Key": "lifecycle-resume"})
	if resume.StatusCode != http.StatusOK {
		t.Fatalf("resume status = %d, want 200 (body: %s)", resume.StatusCode, resumeBody)
	}
	h.assertConforms(resume, resumeBody)
	var resumed struct {
		Status string `json:"status"`
	}
	h.decode(resumeBody, &resumed)
	if resumed.Status != "created" {
		t.Errorf("resume status = %q, want created", resumed.Status)
	}

	cancel, cancelBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/cancel", h.testSecret,
		map[string]any{"reason": "no longer needed"}, map[string]string{"Idempotency-Key": "lifecycle-cancel"})
	if cancel.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200 (body: %s)", cancel.StatusCode, cancelBody)
	}
	h.assertConforms(cancel, cancelBody)
	var canceled struct {
		Status string `json:"status"`
	}
	h.decode(cancelBody, &canceled)
	if canceled.Status != "canceled" {
		t.Errorf("cancel status = %q, want canceled", canceled.Status)
	}
	replay, replayBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/cancel", h.testSecret,
		map[string]any{"reason": "no longer needed"}, map[string]string{"Idempotency-Key": "lifecycle-cancel"})
	if replay.StatusCode != http.StatusOK {
		t.Fatalf("cancel replay status = %d, want 200 (body: %s)", replay.StatusCode, replayBody)
	}
	if replay.Header.Get("Idempotent-Replayed") != "true" {
		t.Error("cancel replay must be marked Idempotent-Replayed")
	}
	var replayed struct {
		Status string `json:"status"`
	}
	h.decode(replayBody, &replayed)
	if replayed.Status != "canceled" {
		t.Errorf("cancel replay status = %q, want canceled", replayed.Status)
	}

	invalid, invalidBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/resume", h.testSecret,
		nil, map[string]string{"Idempotency-Key": "lifecycle-invalid-resume"})
	if invalid.StatusCode != http.StatusConflict {
		t.Fatalf("invalid resume status = %d, want 409 (body: %s)", invalid.StatusCode, invalidBody)
	}
	h.assertConforms(invalid, invalidBody)
	assertErrorCode(t, invalidBody, "invalid_state")
}

func TestMandateLifecycleCommandsAreTenantIsolated(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "keep this private",
	}, map[string]string{"Idempotency-Key": "isolated-lifecycle-create"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	var created struct {
		Id string `json:"id"`
	}
	h.decode(body, &created)
	if err := h.store.UpdateMandateStatus(
		resp.Request.Context(),
		created.Id,
		storage.StatusUpdate{Status: "working"},
	); err != nil {
		t.Fatalf("seed working status: %v", err)
	}

	otherOrgID := ids.New("org")
	if err := h.store.CreateOrganization(
		resp.Request.Context(),
		otherOrgID,
		"Other Conformance Org",
		service.CurrentAPIVersion,
		[]byte(`{}`),
	); err != nil {
		t.Fatalf("seed other organization: %v", err)
	}
	otherSecret := seedKey(t, h.store, otherOrgID, "test")
	cases := []struct {
		name   string
		secret string
		key    string
	}{
		{name: "different organization", secret: otherSecret, key: "isolated-other-org"},
		{name: "different mode", secret: h.liveSecret, key: "isolated-live-mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, gotBody := h.call(http.MethodPost, "/v1/mandates/"+created.Id+"/cancel", tc.secret,
				nil, map[string]string{"Idempotency-Key": tc.key})
			if got.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d, want 404 (body: %s)", got.StatusCode, gotBody)
			}
			h.assertConforms(got, gotBody)
			assertErrorCode(t, gotBody, "resource_missing")
		})
	}

	head, err := h.store.GetMandate(resp.Request.Context(), created.Id, h.orgID, "test")
	if err != nil {
		t.Fatalf("load mandate after isolated commands: %v", err)
	}
	if head.Status != "working" {
		t.Errorf("status after isolated commands = %q, want working", head.Status)
	}
}

func TestCancelUnknownMandateIsNotFound(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates/mnd_00000000000000000000000000/cancel",
		h.testSecret, nil, map[string]string{"Idempotency-Key": "cancel-missing"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "resource_missing")
}

func TestMandateAmendmentsConformAndPaginate(t *testing.T) {
	h := newHarness(t)
	agentID := h.seedGrantableAgent(t)
	resp, body := h.call(http.MethodPost, "/v1/mandates", h.testSecret, map[string]any{
		"agent": agentID, "objective": "finish under bounded authority",
	}, map[string]string{"Idempotency-Key": "amendment-mandate-create"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	var mandate struct {
		Id string `json:"id"`
	}
	h.decode(body, &mandate)

	firstRequest := map[string]any{
		"authority": map[string]any{
			"capabilities":    []string{"email.send"},
			"maximum_actions": 3,
		},
		"reason":           "bound the remaining actions",
		"expected_version": 1,
	}
	first, firstBody := h.call(
		http.MethodPost,
		"/v1/mandates/"+mandate.Id+"/amendments",
		h.testSecret,
		firstRequest,
		map[string]string{"Idempotency-Key": "amendment-first"},
	)
	if first.StatusCode != http.StatusCreated {
		t.Fatalf("first amendment status = %d, want 201 (body: %s)", first.StatusCode, firstBody)
	}
	h.assertConforms(first, firstBody)
	var firstAmendment struct {
		Id                string         `json:"id"`
		Object            string         `json:"object"`
		Version           int            `json:"version"`
		PreviousAuthority map[string]any `json:"previous_authority"`
		Authority         map[string]any `json:"authority"`
	}
	h.decode(firstBody, &firstAmendment)
	if firstAmendment.Id == "" || firstAmendment.Object != "mandate_amendment" || firstAmendment.Version != 2 {
		t.Errorf("first amendment = %+v", firstAmendment)
	}

	replay, replayBody := h.call(
		http.MethodPost,
		"/v1/mandates/"+mandate.Id+"/amendments",
		h.testSecret,
		firstRequest,
		map[string]string{"Idempotency-Key": "amendment-first"},
	)
	if replay.StatusCode != http.StatusCreated || replay.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("amendment replay status = %d, header = %q (body: %s)",
			replay.StatusCode, replay.Header.Get("Idempotent-Replayed"), replayBody)
	}

	second, secondBody := h.call(
		http.MethodPost,
		"/v1/mandates/"+mandate.Id+"/amendments",
		h.testSecret,
		map[string]any{
			"authority": map[string]any{
				"capabilities":    []string{"email.send"},
				"maximum_actions": 2,
			},
			"reason":           "tighten once more",
			"expected_version": 2,
		},
		map[string]string{"Idempotency-Key": "amendment-second"},
	)
	if second.StatusCode != http.StatusCreated {
		t.Fatalf("second amendment status = %d, want 201 (body: %s)", second.StatusCode, secondBody)
	}
	h.assertConforms(second, secondBody)

	list, listBody := h.call(
		http.MethodGet,
		"/v1/mandates/"+mandate.Id+"/amendments?limit=1",
		h.testSecret,
		nil,
		nil,
	)
	if list.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200 (body: %s)", list.StatusCode, listBody)
	}
	h.assertConforms(list, listBody)
	var page struct {
		Data []struct {
			Version int `json:"version"`
		} `json:"data"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	h.decode(listBody, &page)
	if len(page.Data) != 1 || page.Data[0].Version != 3 || !page.HasMore || page.NextCursor == nil {
		t.Fatalf("first amendment page = %+v", page)
	}
	next, nextBody := h.call(
		http.MethodGet,
		"/v1/mandates/"+mandate.Id+"/amendments?limit=1&after="+*page.NextCursor,
		h.testSecret,
		nil,
		nil,
	)
	if next.StatusCode != http.StatusOK {
		t.Fatalf("next page status = %d, want 200 (body: %s)", next.StatusCode, nextBody)
	}
	h.assertConforms(next, nextBody)
	var nextPage struct {
		Data []struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	h.decode(nextBody, &nextPage)
	if len(nextPage.Data) != 1 || nextPage.Data[0].Version != 2 {
		t.Errorf("next amendment page = %+v", nextPage)
	}

	stale, staleBody := h.call(
		http.MethodPost,
		"/v1/mandates/"+mandate.Id+"/amendments",
		h.testSecret,
		firstRequest,
		map[string]string{"Idempotency-Key": "amendment-stale"},
	)
	if stale.StatusCode != http.StatusConflict {
		t.Fatalf("stale amendment status = %d, want 409 (body: %s)", stale.StatusCode, staleBody)
	}
	h.assertConforms(stale, staleBody)
	assertErrorCode(t, staleBody, "conflict")
	assertErrorParam(t, staleBody, "expected_version")

	otherOrgID := ids.New("org")
	if err := h.store.CreateOrganization(
		resp.Request.Context(),
		otherOrgID,
		"Other Amendment Org",
		service.CurrentAPIVersion,
		[]byte(`{}`),
	); err != nil {
		t.Fatalf("seed other organization: %v", err)
	}
	otherSecret := seedKey(t, h.store, otherOrgID, "test")
	isolatedSecrets := []string{h.liveSecret, otherSecret}
	for _, secret := range isolatedSecrets {
		isolated, isolatedBody := h.call(
			http.MethodGet,
			"/v1/mandates/"+mandate.Id+"/amendments",
			secret,
			nil,
			nil,
		)
		if isolated.StatusCode != http.StatusNotFound {
			t.Fatalf("isolated list status = %d, want 404 (body: %s)", isolated.StatusCode, isolatedBody)
		}
		h.assertConforms(isolated, isolatedBody)
	}
}
