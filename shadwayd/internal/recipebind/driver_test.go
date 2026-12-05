package recipebind

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const orderAction = "purchasing.file_order"

// orderGraph looks the order up, computes a total, writes one tracker row,
// verifies it, and returns the row id. The write can be taken back.
func orderGraph() recipe.Graph {
	return recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "po", Type: recipe.TypeText, Required: true}, {Name: "amount", Type: recipe.TypeNumber}}},
			{ID: "find", Type: recipe.NodeLookUp, Connector: &recipe.ConnectorSpec{Connector: "sheets", Object: "orders"}, Match: map[string]string{"PO": "inputs.po"}},
			{ID: "shape", Type: recipe.NodeMap, Values: map[string]string{"total": "inputs.amount * 2", "title": `"PO " & inputs.po`}},
			{ID: "add_row", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: "excel", Object: "rows"},
				Values: map[string]string{"PO": "inputs.po", "Total": "shape.total"},
				Write:  &recipe.WriteSpec{Idempotency: recipe.IdemExternalID}},
			{ID: "check_row", Type: recipe.NodeVerify, Target: "add_row", Expect: map[string]string{"Total": "shape.total"}},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"row": "add_row.id", "ok": "check_row.verified", "found": "find.found"}},
			{ID: "undo_row", Type: recipe.NodeUndo, Target: "add_row", Connector: &recipe.ConnectorSpec{Connector: "excel", Object: "rows", Operation: "delete"},
				Match: map[string]string{"id": "add_row.id"}},
		},
		Edges: []recipe.Edge{
			{From: "inputs", To: "find"}, {From: "find", To: "shape"}, {From: "shape", To: "add_row"},
			{From: "add_row", To: "check_row"}, {From: "check_row", To: "result"},
		},
	}
}

func writeKey(opID string, seq int) string { return idempotencyKey(opID, seq) }

// addRowSeq is the journal position of add_row in orderGraph's walk.
const addRowSeq = 4

func outcomeOf(t *testing.T, op storage.Operation) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(op.Outcome, &out); err != nil {
		t.Fatalf("outcome %s: %v", op.Outcome, err)
	}
	return out
}

func TestFiringRunsAndVerifies(t *testing.T) {
	h, _ := newHarness(t, orderAction, orderGraph())
	opID := h.place(orderAction, map[string]any{"po": "PO-7", "amount": 21.0}, 0)

	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatalf("drive: %v", err)
	}
	op := h.op(opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s: %s)", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if got := h.reg.calls(writeKey(opID, addRowSeq)); got != 1 {
		t.Fatalf("writes for add_row = %d, want 1", got)
	}
	if want := []string{opID + "#check_row"}; !slices.Equal(op.EvidenceRefs, want) {
		t.Fatalf("evidence = %v, want %v", op.EvidenceRefs, want)
	}
	out := outcomeOf(t, op)
	outputs := out["outputs"].(map[string]any)
	if outputs["row"] != "row-1" || outputs["ok"] != true || outputs["found"] != false {
		t.Fatalf("outputs = %+v", outputs)
	}
	if _, ok := out["verified"].(map[string]any)["check_row"]; !ok {
		t.Fatalf("verified facts missing: %+v", out)
	}
	steps, err := h.store.ListRecipeSteps(context.Background(), opID)
	if err != nil {
		t.Fatal(err)
	}
	var nodes []string
	for _, st := range steps {
		nodes = append(nodes, st.NodeID)
	}
	want := []string{"inputs", "find", "shape", "add_row", "check_row", "result"}
	if len(nodes) != len(want) {
		t.Fatalf("journal = %v, want %v", nodes, want)
	}
	for i := range want {
		if nodes[i] != want[i] {
			t.Fatalf("journal = %v, want %v", nodes, want)
		}
	}
	if steps[3].Kind != storage.RecipeStepWrite || steps[3].EffectIndex == nil {
		t.Fatalf("write step = %+v", steps[3])
	}
	firing, err := h.store.GetRecipeFiring(context.Background(), opID)
	if err != nil || string(firing.Written) == "[]" {
		t.Fatalf("firing written list = %s, %v", firing.Written, err)
	}
	// The write was judged as the step's own effect, granted by the recipe.
	effs, err := h.store.ListRecentOperationEffects(context.Background(), opID, 10)
	if err != nil || len(effs) != 1 {
		t.Fatalf("effects = %+v, %v", effs, err)
	}
	if effs[0].GuardVerdict != "allow" || effs[0].GuardReason != "granted_by:"+orderAction || effs[0].Resolution != storage.ResolutionApplied {
		t.Fatalf("effect = %+v", effs[0])
	}
}

// TestCrashMidDispatchNeverDuplicates is the durability proof: a drive that
// dies after the connector applied a write, but before the ledger recorded it,
// leaves the effect dispatching. The next drive verifies the write landed and
// finishes, without sending it again and without re-reading what the first
// drive journaled.
func TestCrashMidDispatchNeverDuplicates(t *testing.T) {
	h, _ := newHarness(t, orderAction, orderGraph())
	opID := h.place(orderAction, map[string]any{"po": "PO-9", "amount": 5.0}, 0)

	ctx, cancel := context.WithCancel(context.Background())
	h.reg.afterDo = func(string) { cancel() } // the process dies right after the write lands
	err := h.drive(ctx, opID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("crashing drive err = %v, want context.Canceled", err)
	}
	h.reg.afterDo = nil
	eff, err := onlyEffect(h, opID)
	if err != nil || eff.Status != storage.EffectDispatching {
		t.Fatalf("after crash effect = %+v, %v, want dispatching", eff, err)
	}
	if err := h.drive(context.Background(), opID); !errors.Is(err, errNotLeased) {
		t.Fatalf("drive before the lease expired = %v, want not leasable", err)
	}

	h.advance(2 * time.Minute)
	h.rebuild() // a fresh process
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatalf("takeover drive: %v", err)
	}
	op := h.op(opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s: %s)", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if got := h.reg.calls(writeKey(opID, addRowSeq)); got != 1 {
		t.Fatalf("add_row sent %d times, want exactly once", got)
	}
	if h.reg.reads != 1 {
		t.Fatalf("lookups = %d, want 1: the takeover must replay the journaled read", h.reg.reads)
	}
	eff, err = onlyEffect(h, opID)
	if err != nil || eff.Status != storage.EffectResolved || eff.Resolution != storage.ResolutionApplied {
		t.Fatalf("effect = %+v, %v, want resolved applied", eff, err)
	}
}

func TestUnavailableWriteRetriesUnderTheSameKey(t *testing.T) {
	h, _ := newHarness(t, orderAction, orderGraph())
	h.reg.failWrite, h.reg.failOnce = recipe.CodeUnavailable, true
	opID := h.place(orderAction, map[string]any{"po": "PO-2", "amount": 1.0}, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpRunning {
		t.Fatalf("status after an unavailable target = %s, want running (deferred)", op.Status)
	}
	if err := h.drive(context.Background(), opID); !errors.Is(err, errNotLeased) {
		t.Fatalf("drive during backoff = %v, want not leasable", err)
	}
	h.advance(2 * time.Minute)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s: %s)", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if got := h.reg.calls(writeKey(opID, addRowSeq)); got != 2 {
		t.Fatalf("attempts under the step's key = %d, want 2", got)
	}
	if len(h.reg.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(h.reg.rows))
	}
}

func TestFiringFailures(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(g *recipe.Graph, reg *fakeRegistry)
		inputs   map[string]any
		wantCode recipe.Code
		wantRows int
	}{
		{"rejected write", func(_ *recipe.Graph, reg *fakeRegistry) { reg.failWrite = recipe.CodeRejected }, nil, recipe.CodeRejected, 0},
		{"check fails before writing", func(g *recipe.Graph, _ *fakeRegistry) {
			g.Nodes = append(g.Nodes, recipe.Node{ID: "sane", Type: recipe.NodeCheck, Condition: "shape.total > 1000", Message: "Too small."})
			rewire(g, "shape", "add_row", "sane")
		}, nil, recipe.CodeRejected, 0},
		{"verify mismatch", func(g *recipe.Graph, _ *fakeRegistry) {
			nodeOf(g, "check_row").Expect = map[string]string{"Total": "shape.total + 1"}
		}, nil, recipe.CodeUnknownOutcome, 0},
		{"action that does not exist", func(g *recipe.Graph, _ *fakeRegistry) {
			g.Nodes = append(g.Nodes, recipe.Node{ID: "other", Type: recipe.NodeUseAction, Action: "purchasing.nothing"})
			rewire(g, "shape", "add_row", "other")
		}, nil, recipe.CodeBadInput, 0},
		{"formula error", func(g *recipe.Graph, _ *fakeRegistry) {
			nodeOf(g, "shape").Values["total"] = "inputs.amount / 0"
		}, nil, recipe.CodeBadInput, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := orderGraph()
			reg := newFakeRegistry()
			tc.mutate(&g, reg)
			h, _ := newHarness(t, orderAction, g)
			h.reg.failWrite = reg.failWrite
			inputs := tc.inputs
			if inputs == nil {
				inputs = map[string]any{"po": "PO-3", "amount": 4.0}
			}
			opID := h.place(orderAction, inputs, 0)
			if err := h.drive(context.Background(), opID); err != nil {
				t.Fatal(err)
			}
			op := h.op(opID)
			if op.Status != storage.OpFailed || op.ErrorCode != string(tc.wantCode) {
				t.Fatalf("status = %s code %q (%s), want failed %q", op.Status, op.ErrorCode, op.ProgressSummary, tc.wantCode)
			}
			if len(h.reg.rows) != tc.wantRows {
				t.Fatalf("rows left = %d, want %d", len(h.reg.rows), tc.wantRows)
			}
			// A failed firing's journal replays to the same failure.
			steps, _ := h.store.ListRecipeSteps(context.Background(), opID)
			if last := steps[len(steps)-1]; last.ErrorCode == "" && tc.wantCode != recipe.CodeUnknownOutcome {
				t.Fatalf("last journaled step %+v carries no error", last)
			}
		})
	}
}

// TestCompensationTakesBackLandedWrites proves an Undo runs, as its own
// judged write, when the firing fails after the write it takes back landed.
func TestCompensationTakesBackLandedWrites(t *testing.T) {
	g := orderGraph()
	g.Nodes = append(g.Nodes, recipe.Node{ID: "late", Type: recipe.NodeCheck, Condition: "false", Message: "A later check failed."})
	rewire(&g, "check_row", "result", "late")
	h, _ := newHarness(t, orderAction, g)
	opID := h.place(orderAction, map[string]any{"po": "PO-4", "amount": 2.0}, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpFailed || op.ErrorCode != string(recipe.CodeRejected) {
		t.Fatalf("status = %s %q", op.Status, op.ErrorCode)
	}
	if len(h.reg.rows) != 0 {
		t.Fatalf("rows = %+v, want the landed row taken back", h.reg.rows)
	}
	effs, err := h.store.ListRecentOperationEffects(context.Background(), opID, 10)
	if err != nil || len(effs) != 2 {
		t.Fatalf("effects = %d, %v, want the write and its undo", len(effs), err)
	}
}

func TestWaitParksAndResumes(t *testing.T) {
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs},
			{ID: "pause", Type: recipe.NodeWait, Wait: &recipe.WaitSpec{Minutes: 30}},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"done": "true"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "pause"}, {From: "pause", To: "result"}},
	}
	h, _ := newHarness(t, "ops.later", g)
	opID := h.place("ops.later", nil, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	op := h.op(opID)
	if op.Status != storage.OpRunning || op.LeaseExpiresAt == nil || !op.LeaseExpiresAt.After(h.clock.Add(29*time.Minute)) {
		t.Fatalf("parked op = %s lease %v", op.Status, op.LeaseExpiresAt)
	}
	h.advance(10 * time.Minute)
	if err := h.drive(context.Background(), opID); !errors.Is(err, errNotLeased) {
		t.Fatalf("drive before the wait ends = %v, want not leasable", err)
	}
	h.advance(25 * time.Minute)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpCompleted {
		t.Fatalf("status after the wait = %s", op.Status)
	}
}

func TestRunawayGuards(t *testing.T) {
	loop := func(maxItems int) recipe.Graph {
		return recipe.Graph{
			Nodes: []recipe.Node{
				{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "items", Type: recipe.TypeList}}},
				{ID: "each", Type: recipe.NodeForEach, Items: "inputs.items", MaxItems: maxItems},
				{ID: "put", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: "excel", Object: "rows"},
					Values: map[string]string{"n": "each.item"}, Write: &recipe.WriteSpec{Idempotency: recipe.IdemStoreClaimed}},
				{ID: "sure", Type: recipe.NodeVerify, Target: "put"},
			},
			Edges: []recipe.Edge{{From: "inputs", To: "each"}, {From: "each", To: "put", Port: recipe.PortEach}, {From: "put", To: "sure"}},
		}
	}
	cases := []struct {
		name       string
		graph      recipe.Graph
		items      int
		wantStatus string
		wantWrites int
	}{
		{"within limits", loop(10), 3, storage.OpCompleted, 3},
		{"fan-out cap stops before any write", loop(2), 3, storage.OpFailed, 0},
		{"per-firing write cap", loop(10), 7, storage.OpFailed, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newHarness(t, "ops.fanout", tc.graph)
			items := make([]any, tc.items)
			for i := range items {
				items[i] = float64(i)
			}
			opID := h.place("ops.fanout", map[string]any{"items": items}, 0)
			if err := h.drive(context.Background(), opID); err != nil {
				t.Fatal(err)
			}
			op := h.op(opID)
			if op.Status != tc.wantStatus || h.reg.totalWrites() != tc.wantWrites {
				t.Fatalf("status = %s (%s), writes = %d; want %s, %d", op.Status, op.ProgressSummary, h.reg.totalWrites(), tc.wantStatus, tc.wantWrites)
			}
		})
	}
}

func TestCanceledFiringStops(t *testing.T) {
	h, _ := newHarness(t, orderAction, orderGraph())
	opID := h.place(orderAction, map[string]any{"po": "PO-5", "amount": 1.0}, 0)
	if _, err := h.store.RequestOperationCancel(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpCanceled || h.reg.totalWrites() != 0 {
		t.Fatalf("status = %s, writes %d", op.Status, h.reg.totalWrites())
	}
}

func TestRevokedAuthorityStopsBeforeWriting(t *testing.T) {
	h, _ := newHarness(t, orderAction, orderGraph())
	h.auth.revoked = true
	opID := h.place(orderAction, map[string]any{"po": "PO-6", "amount": 1.0}, 0)
	if err := h.drive(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	if op := h.op(opID); op.Status != storage.OpFailed || h.reg.totalWrites() != 0 || h.reg.reads != 0 {
		t.Fatalf("status = %s, reads %d writes %d", op.Status, h.reg.reads, h.reg.totalWrites())
	}
}

func TestChannelPlacement(t *testing.T) {
	h, taskID := newHarness(t, orderAction, orderGraph())
	first := h.place(orderAction, map[string]any{"po": "PO-8"}, 3)
	again := h.place(orderAction, map[string]any{"po": "PO-8"}, 3)
	if first != again {
		t.Fatalf("replayed placement = %s, want %s", again, first)
	}
	cases := []struct {
		name     string
		action   string
		key      string
		wantCode string
	}{
		{"unpinned name", "purchasing.other", "exec:" + taskID + ":9:0", channel.ErrCodeUnknownAction},
		{"foreign key", orderAction, "not-a-loop-key", channel.ErrCodeUnknownAction},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := NewChannel(h.store).Execute(context.Background(), shadway.Execution{
				Action: shadway.Action{Name: tc.action}, IdempotencyKey: tc.key,
			})
			if err != nil || res.OK || res.Err != tc.wantCode {
				t.Fatalf("result = %+v, %v, want refusal %q", res, err, tc.wantCode)
			}
		})
	}
}

func nodeOf(g *recipe.Graph, id string) *recipe.Node {
	for i := range g.Nodes {
		if g.Nodes[i].ID == id {
			return &g.Nodes[i]
		}
	}
	panic("no node " + id)
}

// rewire inserts node between from and to.
func rewire(g *recipe.Graph, from, to, node string) {
	for i := range g.Edges {
		if g.Edges[i].From == from && g.Edges[i].To == to {
			g.Edges[i].To = node
		}
	}
	g.Edges = append(g.Edges, recipe.Edge{From: node, To: to})
}

func onlyEffect(h *harness, opID string) (storage.OperationEffect, error) {
	effs, err := h.store.ListRecentOperationEffects(context.Background(), opID, 10)
	if err != nil {
		return storage.OperationEffect{}, err
	}
	if len(effs) != 1 {
		return storage.OperationEffect{}, errors.New("want exactly one effect")
	}
	return effs[0], nil
}

// TestTenStepFiringSurvivesACrashAtEveryWrite is the P3 exit criterion: a
// ten-step recipe with two writes, each judged and fenced on its own, crashes
// right after each write lands and still finishes with every write sent
// exactly once.
func TestTenStepFiringSurvivesACrashAtEveryWrite(t *testing.T) {
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "po", Type: recipe.TypeText, Required: true}, {Name: "amount", Type: recipe.TypeNumber}}},
			{ID: "find", Type: recipe.NodeLookUp, Connector: &recipe.ConnectorSpec{Connector: "sheets", Object: "orders"}, Match: map[string]string{"PO": "inputs.po"}},
			{ID: "shape", Type: recipe.NodeMap, Values: map[string]string{"total": "inputs.amount * 2"}},
			{ID: "big", Type: recipe.NodeIf, Condition: "shape.total > 10"},
			{ID: "sane", Type: recipe.NodeCheck, Condition: "shape.total < 100000", Message: "Too large."},
			{ID: "add_row", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: "excel", Object: "rows"},
				Values: map[string]string{"PO": "inputs.po", "Total": "shape.total"},
				Write:  &recipe.WriteSpec{Idempotency: recipe.IdemExternalID}},
			{ID: "check_row", Type: recipe.NodeVerify, Target: "add_row", Expect: map[string]string{"Total": "shape.total"}},
			{ID: "log", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: "excel", Object: "log"},
				Values: map[string]string{"Note": `"filed " & add_row.id`},
				Write:  &recipe.WriteSpec{Idempotency: recipe.IdemStoreClaimed}},
			{ID: "check_log", Type: recipe.NodeVerify, Target: "log"},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"row": "add_row.id", "log": "log.id"}},
		},
		Edges: []recipe.Edge{
			{From: "inputs", To: "find"}, {From: "find", To: "shape"}, {From: "shape", To: "big"},
			{From: "big", To: "sane", Port: recipe.PortThen}, {From: "sane", To: "add_row"},
			{From: "add_row", To: "check_row"}, {From: "check_row", To: "log"}, {From: "log", To: "check_log"},
			{From: "check_log", To: "result"},
		},
	}
	h, _ := newHarness(t, "purchasing.file_big_order", g)
	opID := h.place("purchasing.file_big_order", map[string]any{"po": "PO-10", "amount": 50.0}, 0)

	crashes := 0
	for drive := 0; drive < 5; drive++ {
		ctx, cancel := context.WithCancel(context.Background())
		h.reg.afterDo = func(string) { cancel() }
		err := h.drive(ctx, opID)
		cancel()
		if errors.Is(err, context.Canceled) {
			crashes++
			h.advance(2 * time.Minute)
			h.rebuild()
			continue
		}
		if err != nil {
			t.Fatalf("drive %d: %v", drive, err)
		}
		if h.op(opID).Status == storage.OpCompleted {
			break
		}
	}
	op := h.op(opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s: %s)", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if crashes != 2 {
		t.Fatalf("crashes = %d, want one after each write", crashes)
	}
	for key, n := range h.reg.doCalls {
		if n != 1 {
			t.Fatalf("write %s sent %d times", key, n)
		}
	}
	if len(h.reg.doCalls) != 2 || h.reg.reads != 1 {
		t.Fatalf("writes = %v, reads = %d", h.reg.doCalls, h.reg.reads)
	}
	steps, _ := h.store.ListRecipeSteps(context.Background(), opID)
	if len(steps) != 10 {
		t.Fatalf("journal has %d steps, want 10", len(steps))
	}
}
