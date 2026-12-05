package recipebind

import (
	"context"
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestParamsNestDottedKeys(t *testing.T) {
	e := newEngine(recipe.KindAction, recipe.Graph{}, "x", nil, nil, nil, Limits{})
	e.vals.set("inputs", map[string]any{"po": "PO-7", "total": 12.0})
	n := recipe.Node{
		Match:  map[string]string{"match_column": `"PO"`, "match_value": "inputs.po"},
		Values: map[string]string{"spreadsheet_id": `"sheet-1"`, "values.PO": "inputs.po", "values.Total": "inputs.total"},
	}
	got, h := e.params(n, e.vals.with(nil))
	if h != nil {
		t.Fatalf("params: %+v", h)
	}
	values, _ := got["values"].(map[string]any)
	if got["match_column"] != "PO" || got["match_value"] != "PO-7" || got["spreadsheet_id"] != "sheet-1" ||
		values["PO"] != "PO-7" || values["Total"] != 12.0 {
		t.Fatalf("params = %+v", got)
	}

	clash := recipe.Node{Values: map[string]string{"values": `"x"`, "values.PO": "inputs.po"}}
	if _, h := e.params(clash, e.vals.with(nil)); h == nil || h.code != recipe.CodeBadInput {
		t.Fatalf("a value and a group of the same name = %+v, want bad input", h)
	}
}

func TestRepeatKeyMakesTwoFiringsOneWrite(t *testing.T) {
	g := orderGraph()
	nodeOf(&g, "add_row").Write.Key = "inputs.po"
	h, _ := newHarness(t, orderAction, g)
	first := h.place(orderAction, map[string]any{"po": "PO-1", "amount": 3.0}, 0)
	second := h.place(orderAction, map[string]any{"po": "PO-1", "amount": 3.0}, 1)
	for _, id := range []string{first, second} {
		if err := h.drive(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if op := h.op(id); op.Status != storage.OpCompleted {
			t.Fatalf("status = %s (%s)", op.Status, op.ProgressSummary)
		}
	}
	h.reg.mu.Lock()
	defer h.reg.mu.Unlock()
	if len(h.reg.rows) != 1 || len(h.reg.byKey) != 1 {
		t.Fatalf("rows = %d, keys = %v; want one row under one key", len(h.reg.rows), h.reg.byKey)
	}
}

func TestUseActionRunsAChildFiring(t *testing.T) {
	const parent = "purchasing.file_and_note"
	child := orderGraph()
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "po", Type: recipe.TypeText, Required: true}}},
			{ID: "file", Type: recipe.NodeUseAction, Action: orderAction, Values: map[string]string{"po": "inputs.po", "amount": "5"},
				Fields: []recipe.Field{{Name: "row", Type: recipe.TypeText}, {Name: "ok", Type: recipe.TypeBoolean}}},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"row": "file.row", "ok": "file.ok"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "file"}, {From: "file", To: "result"}},
	}
	h, _ := newHarness(t, parent, g)
	// The child is published in the workspace but not pinned on the job: the
	// parent's grant covers its writes.
	pub := publishOnly(t, h, orderAction, child)

	opID := h.place(parent, map[string]any{"po": "PO-9"}, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	kid, err := h.store.GetOperationByExecutionKey(context.Background(), "recipe:"+opID+":2")
	if err != nil {
		t.Fatalf("child firing: %v", err)
	}
	firing, err := h.store.GetRecipeFiring(context.Background(), kid.ID)
	if err != nil || firing.CapabilityRevisionID != pub.Revision.ID || kid.ParentOperationID != opID {
		t.Fatalf("child = %+v %+v, %v", kid, firing, err)
	}
	if err := h.drive(context.Background(), kid.ID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(kid.ID); op.Status != storage.OpCompleted {
		t.Fatalf("child status = %s (%s)", op.Status, op.ProgressSummary)
	}
	// The child's settle wakes the parked parent (operation.Service does this
	// when it routes the child's wake), so no time has to pass.
	if woke, err := h.store.WakeParkedOperation(context.Background(), opID); err != nil || !woke {
		t.Fatalf("wake parked parent = %v, %v; want it parked on the child", woke, err)
	}
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("parent status = %s (%s)", op.Status, op.ProgressSummary)
	}
	// The child's Verify steps passing is the parent's proof.
	if want := []string{opID}; !slices.Equal(op.EvidenceRefs, want) {
		t.Fatalf("evidence = %v, want %v", op.EvidenceRefs, want)
	}
	outputs := outcomeOf(t, op)["outputs"].(map[string]any)
	if outputs["row"] == nil || outputs["ok"] != true {
		t.Fatalf("outputs = %+v", outputs)
	}
	if h.reg.totalWrites() != 1 {
		t.Fatalf("writes = %d, want 1", h.reg.totalWrites())
	}
}

func TestUseActionRefusesALoop(t *testing.T) {
	const name = "ops.self"
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs},
			{ID: "again", Type: recipe.NodeUseAction, Action: name},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "again"}},
	}
	h, _ := newHarness(t, name, g)
	opID := h.place(name, nil, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) {
		t.Fatalf("status = %s (%s) %s, want a rejected loop", op.Status, op.ErrorCode, op.ProgressSummary)
	}
}

func TestNestingRidesInBounds(t *testing.T) {
	n := nesting{Depth: 1, GrantedBy: "root.action", Chain: []string{"cap_a"}}
	op := storage.Operation{Bounds: mustMarshal(map[string]any{"nesting": n})}
	got := nestingOf(op)
	if got.Depth != 1 || got.grant("child.action") != "root.action" || !slices.Equal(got.Chain, []string{"cap_a"}) {
		t.Fatalf("nesting = %+v", got)
	}
	if (nesting{}).grant("own.action") != "own.action" {
		t.Fatal("a top-level firing is covered by its own grant")
	}
}

// publishOnly publishes a graph as a workspace action without pinning it on
// the harness's job.
func publishOnly(t *testing.T, h *harness, name string, g recipe.Graph) storage.PublishedRevision {
	t.Helper()
	raw := mustMarshal(g)
	hash, err := recipe.Hash(g)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := h.store.PublishGraphRevision(context.Background(), storage.NewGraphRevision{
		OrgID: h.orgID, Mode: "test", Name: name, ExecutionMode: "available", Description: "Test recipe.",
		Risk: "custom", Effect: "write", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`), Authorize: []byte(`{}`),
		Verify: "read_after_write", Idempotency: "reconcilable", SchemaHash: hash, Kind: string(recipe.KindAction), Graph: raw, GraphHash: hash,
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	return pub
}

func TestPreconditionRefusesBeforeAnyStep(t *testing.T) {
	g := orderGraph()
	g.Contract = &recipe.ContractSpec{Preconditions: []recipe.Precondition{{Formula: "inputs.amount > 0", Message: "The order needs a positive amount."}}}
	h, _ := newHarness(t, orderAction, g)
	opID := h.place(orderAction, map[string]any{"po": "PO-1", "amount": -5.0}, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) || op.ProgressSummary != "The order needs a positive amount." {
		t.Fatalf("status = %s (%s) %q", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if h.reg.reads != 0 || h.reg.totalWrites() != 0 {
		t.Fatalf("reads = %d, writes = %d; want none", h.reg.reads, h.reg.totalWrites())
	}
}

func TestUseActionRunsOnlyItsPinnedContract(t *testing.T) {
	const parent = "purchasing.file_pinned"
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs},
			{ID: "file", Type: recipe.NodeUseAction, Action: orderAction, ActionContract: 7, Values: map[string]string{"po": `"PO-1"`, "amount": "1"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "file"}},
	}
	h, _ := newHarness(t, parent, g)
	publishOnly(t, h, orderAction, orderGraph())
	opID := h.place(parent, nil, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeBadInput) {
		t.Fatalf("status = %s (%s) %s, want a refusal: contract 7 does not exist", op.Status, op.ErrorCode, op.ProgressSummary)
	}
}
