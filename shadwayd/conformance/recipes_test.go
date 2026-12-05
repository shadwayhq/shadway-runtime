package conformance

import (
	"net/http"
	"testing"
)

// Actions over the wire: publishing a graph as an immutable revision,
// asking Shadway to change one, restoring an earlier revision, archiving with
// a used-by list, and the workspace events those changes emit. Validation
// rules are proven in the recipe package; these tests prove the HTTP
// contract.

// poGraph is a small valid action: inputs, one fenced write with its repeat
// key, a Verify step, and an output.
func poGraph() map[string]any {
	return map[string]any{
		"nodes": []any{
			map[string]any{"id": "inputs", "type": "inputs",
				"fields": []any{map[string]any{"name": "po_number", "type": "text", "required": true}, map[string]any{"name": "amount", "type": "number"}},
			},
			map[string]any{"id": "add_row", "type": "create",
				"connector": map[string]any{"connector": "microsoft_excel", "object": "rows"},
				"values":    map[string]any{"PO": "inputs.po_number", "Total": "inputs.amount"},
				"write":     map[string]any{"idempotency": "external_id", "key": "inputs.po_number"},
			},
			map[string]any{"id": "check_row", "type": "verify", "target": "add_row"},
			map[string]any{"id": "result", "type": "output", "values": map[string]any{"row": "add_row.id"}},
		},
		"edges": []any{
			map[string]any{"from": "inputs", "to": "add_row"},
			map[string]any{"from": "add_row", "to": "check_row"},
			map[string]any{"from": "check_row", "to": "result"},
		},
	}
}

// unverifiedPOGraph is poGraph without its Verify step, which no publish
// accepts.
func unverifiedPOGraph() map[string]any {
	g := poGraph()
	nodes := g["nodes"].([]any)
	g["nodes"] = []any{nodes[0], nodes[1], nodes[3]}
	g["edges"] = []any{
		map[string]any{"from": "inputs", "to": "add_row"},
		map[string]any{"from": "add_row", "to": "result"},
	}
	return g
}

type revisionBody struct {
	Id         string `json:"id"`
	Capability string `json:"capability"`
	Revision   int32  `json:"revision"`
	Kind       string `json:"kind"`
	Livemode   bool   `json:"livemode"`
	GraphHash  string `json:"graph_hash"`
	Safety     struct {
		Effect string `json:"effect"`
		Writes []struct {
			Node         string   `json:"node"`
			SpendBearing bool     `json:"spend_bearing"`
			VerifiedBy   []string `json:"verified_by"`
		} `json:"writes"`
	} `json:"safety"`
}

// publishPOAction publishes the PO action in test mode.
func (h *harness) publishPOAction(name string) revisionBody {
	h.t.Helper()
	resp, body := h.call(http.MethodPost, "/v1/actions", h.testSecret, map[string]any{
		"name": name, "description": "File a purchase order in the tracker.", "graph": poGraph(),
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		h.t.Fatalf("publish status = %d (body: %s)", resp.StatusCode, body)
	}
	var rev revisionBody
	h.decode(body, &rev)
	return rev
}

func TestPublishActionConforms(t *testing.T) {
	h := newHarness(t)

	// An unverified write does not publish.
	resp, body := h.call(http.MethodPost, "/v1/actions", h.testSecret, map[string]any{
		"name": "purchasing.file_order", "description": "File a purchase order.", "graph": unverifiedPOGraph(),
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unverified publish status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodPost, "/v1/actions", h.testSecret, map[string]any{
		"name": "purchasing.file_order", "description": "File a purchase order.", "graph": poGraph(),
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var rev revisionBody
	h.decode(body, &rev)
	if rev.Revision != 1 || rev.Kind != "action" || rev.Livemode || len(rev.GraphHash) != 64 {
		t.Fatalf("revision = %+v", rev)
	}
	if rev.Safety.Effect != "write" || len(rev.Safety.Writes) != 1 || rev.Safety.Writes[0].Node != "add_row" ||
		rev.Safety.Writes[0].SpendBearing || len(rev.Safety.Writes[0].VerifiedBy) != 1 {
		t.Fatalf("safety = %+v, want the write's own answer", rev.Safety)
	}

	// A name is published once; later versions are revisions of it.
	resp, body = h.call(http.MethodPost, "/v1/actions", h.testSecret, map[string]any{
		"name": "purchasing.file_order", "description": "File a purchase order.", "graph": poGraph(),
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second publish status = %d, want 409 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodGet, "/v1/capabilities/"+rev.Capability, h.testSecret, nil, nil)
	h.assertConforms(resp, body)
	var c struct {
		Kind          string `json:"kind"`
		ExecutionMode string `json:"execution_mode"`
		Effect        string `json:"effect"`
	}
	h.decode(body, &c)
	// No recipe runtime is wired into the conformance server, so publishing
	// records the revision but nothing can run it yet.
	if c.Kind != "action" || c.ExecutionMode != "unavailable" || c.Effect != "write" {
		t.Fatalf("capability = %+v", c)
	}
	for _, path := range []string{
		"/v1/capabilities/" + rev.Capability + "/revisions",
		"/v1/capabilities/" + rev.Capability + "/revisions/1",
	} {
		resp, body = h.call(http.MethodGet, path, h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d (body: %s)", path, resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	}

	// The publish is a workspace event, in its own mode only.
	resp, body = h.call(http.MethodGet, "/v1/workspace_events?subject="+rev.Capability, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list workspace events status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var list struct {
		Data []struct {
			Id   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	}
	h.decode(body, &list)
	if len(list.Data) != 1 || list.Data[0].Type != "capability.published" {
		t.Fatalf("events = %+v, want the publish", list.Data)
	}
	resp, body = h.call(http.MethodGet, "/v1/workspace_events/"+list.Data[0].Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get workspace event status = %d", resp.StatusCode)
	}
	h.assertConforms(resp, body)
	resp, _ = h.call(http.MethodGet, "/v1/workspace_events/"+list.Data[0].Id, h.liveSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("test event visible in live mode: %d", resp.StatusCode)
	}
}

func TestChangeAndRestoreConform(t *testing.T) {
	h := newHarness(t)
	rev := h.publishPOAction("purchasing.file_order")

	resp, body := h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/changes", h.testSecret, map[string]any{"message": "  "}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty change status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/changes", h.testSecret, map[string]any{
		"message": "Put the total in the Amount column.",
	}, nil)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("change status = %d, want 202 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var change struct {
		Id       string `json:"id"`
		Status   string `json:"status"`
		Revision any    `json:"revision"`
	}
	h.decode(body, &change)
	if change.Status != "queued" || change.Revision != nil {
		t.Fatalf("change = %+v, want queued with no revision yet", change)
	}
	resp, body = h.call(http.MethodGet, "/v1/capabilities/"+rev.Capability+"/changes/"+change.Id, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get change status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	// Publish a second revision, then restore the first as the third.
	graph := poGraph()
	graph["nodes"].([]any)[1].(map[string]any)["values"].(map[string]any)["Amount"] = "inputs.amount"
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions", h.testSecret, map[string]any{
		"expected_revision": 1, "graph": graph,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish revision status = %d (body: %s)", resp.StatusCode, body)
	}
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions/1/restore", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("restore status = %d, want 201 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var restored revisionBody
	h.decode(body, &restored)
	if restored.Revision != 3 || restored.GraphHash != rev.GraphHash {
		t.Fatalf("restored = %+v, want revision 3 with the first graph", restored)
	}
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions/9/restore", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("restore missing status = %d, want 404 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestPublishCapabilityRevisionConforms(t *testing.T) {
	h := newHarness(t)
	rev := h.publishPOAction("purchasing.file_order")

	graph := poGraph()
	nodes := graph["nodes"].([]any)
	nodes[1].(map[string]any)["write"].(map[string]any)["amount"] = "inputs.amount"
	resp, body := h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions", h.testSecret, map[string]any{
		"expected_revision": 1, "graph": graph,
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish revision status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var rev2 revisionBody
	h.decode(body, &rev2)
	if rev2.Revision != 2 || !rev2.Safety.Writes[0].SpendBearing {
		t.Fatalf("revision 2 = %+v", rev2)
	}

	// Stale expected revision.
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions", h.testSecret, map[string]any{
		"expected_revision": 1, "graph": poGraph(),
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale publish status = %d, want 409 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	// An unverified write does not publish.
	bad := unverifiedPOGraph()
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/revisions", h.testSecret, map[string]any{
		"expected_revision": 2, "graph": bad,
	}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unverified publish status = %d, want 400 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestArchiveAndUsagesConform(t *testing.T) {
	h := newHarness(t)
	rev := h.publishPOAction("purchasing.file_order")

	resp, body := h.call(http.MethodGet, "/v1/capabilities/"+rev.Capability+"/usages", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("usages status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/archive", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var c struct {
		Status string `json:"status"`
	}
	h.decode(body, &c)
	if c.Status != "archived" {
		t.Fatalf("status = %q, want archived", c.Status)
	}

	resp, body = h.call(http.MethodPatch, "/v1/capabilities/"+rev.Capability, h.testSecret, map[string]any{"status": "active"}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("reactivate status = %d, want 409 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

func TestWorkspaceEventStreamConforms(t *testing.T) {
	h := newHarness(t)
	rev := h.publishPOAction("purchasing.file_order")

	resp, r := h.openStream(t, "/v1/workspace_events/stream", h.testSecret, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream status = %d, content type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	id, ev := readStreamEvent(t, r)
	if ev.Object != "workspace_event" || ev.Type != "capability.published" || id != ev.Id {
		t.Fatalf("first frame = %s %+v", id, ev)
	}

	// Archiving arrives live on the open stream.
	h.call(http.MethodPost, "/v1/capabilities/"+rev.Capability+"/archive", h.testSecret, nil, nil)
	_, next := readStreamEvent(t, r)
	if next.Type != "capability.archived" || next.Sequence <= ev.Sequence {
		t.Fatalf("next frame = %+v", next)
	}

	// Resuming after the first event skips it.
	_, r2 := h.openStream(t, "/v1/workspace_events/stream", h.testSecret, map[string]string{"Last-Event-ID": id})
	_, resumed := readStreamEvent(t, r2)
	if resumed.Type != "capability.archived" {
		t.Fatalf("resumed frame = %+v, want the archive", resumed)
	}

	resp, body := h.call(http.MethodGet, "/v1/workspace_events/stream", h.testSecret, nil, map[string]string{"Last-Event-ID": "wev_01K2GZ3A2B3C4D5E6F7GHJKMNP"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown Last-Event-ID status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}

// renewalGraph is an action with a stated contract: a guaranteed fixed term.
func renewalGraph() map[string]any {
	return map[string]any{
		"nodes": []any{
			map[string]any{"id": "inputs", "type": "inputs", "fields": []any{map[string]any{"name": "vendor", "type": "text", "required": true}}},
			map[string]any{"id": "add_row", "type": "create",
				"connector": map[string]any{"connector": "microsoft_excel", "object": "row"},
				"values":    map[string]any{"values.Vendor": "inputs.vendor", "values.Term": "12"},
				"write":     map[string]any{"idempotency": "lookup_before_create", "key": "inputs.vendor"},
			},
			map[string]any{"id": "check_row", "type": "verify", "target": "add_row"},
		},
		"edges": []any{map[string]any{"from": "inputs", "to": "add_row"}, map[string]any{"from": "add_row", "to": "check_row"}},
		"contract": map[string]any{
			"preconditions": []any{map[string]any{"formula": "len(inputs.vendor) > 0", "message": "Name the vendor."}},
			"guarantees":    []any{map[string]any{"statement": "Renews for 12 months", "write": "add_row", "fields": []any{"values.Term"}}},
		},
	}
}

func TestActionRevisionCarriesItsContractConforms(t *testing.T) {
	h := newHarness(t)
	resp, body := h.call(http.MethodPost, "/v1/actions", h.testSecret, map[string]any{
		"name": "legal.renew_contract", "description": "Renew a vendor contract.", "graph": renewalGraph(),
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	type versioned struct {
		Capability            string `json:"capability"`
		Revision              int32  `json:"revision"`
		ContractVersion       *int32 `json:"contract_version"`
		ImplementationVersion *int32 `json:"implementation_version"`
		Contract              *struct {
			Preconditions []any `json:"preconditions"`
			Guarantees    []struct {
				Terms map[string]string `json:"terms"`
			} `json:"guarantees"`
		} `json:"contract"`
	}
	var first versioned
	h.decode(body, &first)
	if first.ContractVersion == nil || *first.ContractVersion != 1 || *first.ImplementationVersion != 1 ||
		first.Contract == nil || len(first.Contract.Preconditions) != 1 || first.Contract.Guarantees[0].Terms["values.Term"] != "12" {
		t.Fatalf("first revision = %s", body)
	}

	// Rewording the description is how the action is described, not what it
	// promises: a new implementation of the same contract.
	resp, body = h.call(http.MethodPost, "/v1/capabilities/"+first.Capability+"/revisions", h.testSecret, map[string]any{
		"expected_revision": first.Revision, "graph": renewalGraph(), "description": "Renew a supplier contract.",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish revision status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var second versioned
	h.decode(body, &second)
	if *second.ContractVersion != 1 || *second.ImplementationVersion != 2 {
		t.Fatalf("second revision = %s, want contract 1 implementation 2", body)
	}
}
