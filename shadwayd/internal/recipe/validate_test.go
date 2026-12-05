package recipe

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// poAutomation is the baseline: when a purchase order row arrives, compute a
// title, check the amount, write a tracker row, verify it, and return its id.
func poAutomation() Graph {
	return Graph{
		Nodes: []Node{
			{ID: "new_po", Type: NodeTrigger, Trigger: &TriggerSpec{Kind: TriggerWebhook, Connector: "google_sheets", Object: "rows", Event: "created", ItemID: "po_number"},
				Fields: []Field{{Name: "po_number", Type: TypeText, Required: true}, {Name: "vendor", Type: TypeText}, {Name: "amount", Type: TypeNumber}, {Name: "lines", Type: TypeList}}},
			{ID: "shape", Type: NodeMap, Values: map[string]string{"title": `upper(new_po.vendor) & " " & new_po.po_number`, "total": "round(new_po.amount * 1.1, 2)"}},
			{ID: "sane", Type: NodeCheck, Condition: "shape.total > 0", Message: "The order total must be positive."},
			{ID: "add_row", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "microsoft_excel", Object: "rows"},
				Values: map[string]string{"PO": "new_po.po_number", "Title": "shape.title", "Total": "shape.total"},
				Write:  &WriteSpec{Idempotency: IdemExternalID, Key: "new_po.po_number"}},
			{ID: "check_row", Type: NodeVerify, Target: "add_row", Expect: map[string]string{"Total": "shape.total"}},
			{ID: "undo_row", Type: NodeUndo, Target: "add_row", Connector: &ConnectorSpec{Connector: "microsoft_excel", Object: "rows", Operation: "delete"},
				Match: map[string]string{"id": "add_row.id"}},
			{ID: "result", Type: NodeOutput, Values: map[string]string{"row_id": "add_row.id", "ok": "check_row.verified"}},
		},
		Edges: []Edge{
			{From: "new_po", To: "shape"},
			{From: "shape", To: "sane"},
			{From: "sane", To: "add_row"},
			{From: "add_row", To: "check_row"},
			{From: "check_row", To: "result"},
		},
	}
}

// loopAction is an action that walks a list, branches, and runs another action.
func loopAction() Graph {
	return Graph{
		Nodes: []Node{
			{ID: "inputs", Type: NodeInputs, Fields: []Field{{Name: "customer", Type: TypeText, Required: true, Role: RoleRecord}, {Name: "limit", Type: TypeNumber}}},
			{ID: "find", Type: NodeLookUp, Connector: &ConnectorSpec{Connector: "google_sheets", Object: "rows"}, Match: map[string]string{"Customer": "inputs.customer"}},
			{ID: "each", Type: NodeForEach, Items: "find.records", MaxItems: 50, Fields: []Field{{Name: "amount", Type: TypeNumber}}},
			{ID: "big", Type: NodeIf, Condition: "each.item.amount > coalesce(inputs.limit, 100)"},
			{ID: "ask", Type: NodeUseAction, Action: "flag_line", Values: map[string]string{"amount": "each.item.amount"}},
			{ID: "tally", Type: NodeMap, Values: map[string]string{"seen": "each.index + 1"}},
			{ID: "pause", Type: NodeWait, Wait: &WaitSpec{Minutes: 5}},
			{ID: "done", Type: NodeOutput, Values: map[string]string{"count": "each.count", "found": "find.found"}},
		},
		Edges: []Edge{
			{From: "inputs", To: "find"},
			{From: "find", To: "each"},
			{From: "each", To: "big", Port: PortEach},
			{From: "big", To: "ask", Port: PortThen},
			{From: "big", To: "tally", Port: PortElse},
			{From: "each", To: "pause", Port: PortDone},
			{From: "pause", To: "done"},
		},
	}
}

func nodeByID(g *Graph, id string) *Node {
	for i := range g.Nodes {
		if g.Nodes[i].ID == id {
			return &g.Nodes[i]
		}
	}
	panic("no node " + id)
}

func removeNode(g *Graph, id string) {
	g.Nodes = slices.DeleteFunc(g.Nodes, func(n Node) bool { return n.ID == id })
	g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == id || e.To == id })
}

func TestValidateBaselinesAreClean(t *testing.T) {
	cases := []struct {
		name  string
		kind  Kind
		graph Graph
	}{
		{"automation", KindAutomation, poAutomation()},
		{"action with loop", KindAction, loopAction()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Validate(tc.kind, tc.graph, Options{})
			if !r.OK() || len(r.Problems) != 0 {
				t.Fatalf("baseline has problems: %+v", r.Problems)
			}
		})
	}
}

func TestValidateReportsProblems(t *testing.T) {
	cases := []struct {
		name     string
		kind     Kind
		base     func() Graph
		mutate   func(g *Graph)
		wantNode string
		wantMsg  string
	}{
		// Structure.
		{"bad kind", Kind("job"), poAutomation, func(*Graph) {}, "", "action or an automation"},
		{"empty graph", KindAutomation, poAutomation, func(g *Graph) { *g = Graph{} }, "", "at least one step"},
		{"bad node id", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").ID = "Shape!" }, "Shape!", "must start with a lowercase letter"},
		{"reserved id", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "result").ID = "true" }, "true", "reserved word"},
		{"duplicate id", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "result").ID = "shape" }, "shape", "share the id"},
		{"unknown type", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Type = "teleport" }, "shape", "not a kind of step"},
		{"dangling edge", KindAutomation, poAutomation, func(g *Graph) { g.Edges = append(g.Edges, Edge{From: "result", To: "ghost"}) }, "result", "does not exist"},
		{"self loop", KindAutomation, poAutomation, func(g *Graph) { g.Edges = append(g.Edges, Edge{From: "shape", To: "shape"}) }, "shape", "connect to itself"},
		{"wrong port", KindAutomation, poAutomation, func(g *Graph) { g.Edges[0].Port = PortThen }, "new_po", `no "then" exit`},
		{"output has no exit", KindAutomation, poAutomation, func(g *Graph) { g.Edges = append(g.Edges, Edge{From: "result", To: "shape"}) }, "result", `no "next" exit`},
		{"port used twice", KindAutomation, poAutomation, func(g *Graph) { g.Edges = append(g.Edges, Edge{From: "shape", To: "result"}) }, "shape", "connected more than once"},
		{"too many nodes", KindAutomation, poAutomation, func(g *Graph) {
			for i := range MaxNodes {
				g.Nodes = append(g.Nodes, Node{ID: "n" + strings.Repeat("x", i%10) + string(rune('a'+i%26)), Type: NodeMap})
			}
		}, "", "at most 200 steps"},
		// Entry.
		{"automation without trigger", KindAutomation, poAutomation, func(g *Graph) { removeNode(g, "new_po") }, "", "exactly one trigger"},
		{"automation with inputs", KindAutomation, poAutomation, func(g *Graph) {
			g.Nodes = append(g.Nodes, Node{ID: "in", Type: NodeInputs})
		}, "in", "starts from a trigger"},
		{"action with trigger", KindAction, loopAction, func(g *Graph) {
			g.Nodes = append(g.Nodes, Node{ID: "t", Type: NodeTrigger, Trigger: &TriggerSpec{Kind: TriggerManual}})
		}, "t", "only an automation has a trigger"},
		{"two inputs", KindAction, loopAction, func(g *Graph) { g.Nodes = append(g.Nodes, Node{ID: "in2", Type: NodeInputs}) }, "", "exactly one inputs step"},
		{"edge into entry", KindAutomation, poAutomation, func(g *Graph) { g.Edges = append(g.Edges, Edge{From: "result", To: "new_po"}) }, "result", `no "next" exit`},
		{"edge into entry from map", KindAction, loopAction, func(g *Graph) {
			g.Edges = append(g.Edges, Edge{From: "tally", To: "inputs"})
		}, "inputs", "Nothing can lead into the starting step"},
		// Cycles and reachability.
		{"cycle", KindAutomation, poAutomation, func(g *Graph) {
			g.Edges = append(g.Edges, Edge{From: "sane", To: "shape"})
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "sane" && e.To == "add_row" })
		}, "shape", "loop back on themselves"},
		{"unreachable", KindAutomation, poAutomation, func(g *Graph) {
			g.Nodes = append(g.Nodes, Node{ID: "orphan", Type: NodeMap, Values: map[string]string{"x": "1"}})
		}, "orphan", "can never run"},
		{"undo wired in", KindAutomation, poAutomation, func(g *Graph) {
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "check_row" })
			g.Edges = append(g.Edges, Edge{From: "check_row", To: "undo_row"})
		}, "undo_row", "cannot be connected into the main path"},
		// Loops.
		{"for-each without body", KindAction, loopAction, func(g *Graph) {
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "each" && e.Port == PortEach })
		}, "each", `Connect the "each" exit`},
		{"loop body entered from outside", KindAction, loopAction, func(g *Graph) {
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "pause" })
			g.Edges = append(g.Edges, Edge{From: "pause", To: "tally"})
		}, "tally", `inside the "each" loop`},
		{"loop item used after loop", KindAction, loopAction, func(g *Graph) {
			nodeByID(g, "done").Values["last"] = "each.item.amount"
		}, "done", `"each.item.amount" does not name a value`},
		{"items not a list", KindAction, loopAction, func(g *Graph) { nodeByID(g, "each").Items = "inputs.limit" }, "each", "goes through a list"},
		{"fan-out cap", KindAction, loopAction, func(g *Graph) { nodeByID(g, "each").MaxItems = MaxForEachItems + 1 }, "each", "at most 1000 items"},
		{"undeclared item field", KindAction, loopAction, func(g *Graph) { nodeByID(g, "big").Condition = "each.item.price > 1" }, "big", `"each.item.price" does not name`},
		// Formulas and types.
		{"formula parse error", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Values["title"] = "upper(" }, "shape", "ends too early"},
		{"reference to later step", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Values["bad"] = "add_row.id" }, "shape", `"add_row.id" does not name`},
		{"reference to other branch is fine but unknown step is not", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Values["bad"] = "nowhere.x" }, "shape", "does not name a value"},
		{"condition not boolean", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "sane").Condition = "shape.total" }, "sane", "must be a yes/no formula"},
		{"missing condition", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "sane").Condition = "" }, "sane", "yes/no test"},
		{"check without message", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "sane").Message = " " }, "sane", "what went wrong"},
		{"map without values", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Values = nil }, "shape", "at least one value"},
		{"map bad name", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "shape").Values["bad name"] = "1" }, "shape", "must start with a letter"},
		{"output without values", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "result").Values = nil }, "result", "at least one value to return"},
		{"bad field name", KindAction, loopAction, func(g *Graph) { nodeByID(g, "inputs").Fields[0].Name = "1st" }, "inputs", "must start with a letter"},
		{"duplicate field", KindAction, loopAction, func(g *Graph) { nodeByID(g, "inputs").Fields[1].Name = "customer" }, "inputs", "Two fields are named"},
		{"field without type", KindAction, loopAction, func(g *Graph) { nodeByID(g, "inputs").Fields[1].Type = "" }, "inputs", "has no type"},
		{"bad role", KindAction, loopAction, func(g *Graph) { nodeByID(g, "inputs").Fields[0].Role = "boss" }, "inputs", "unknown role"},
		// Triggers.
		{"trigger without spec", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger = nil }, "new_po", "Choose what starts"},
		{"unknown trigger kind", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.Kind = "carrier_pigeon" }, "new_po", "is not a trigger"},
		{"webhook without object", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.Object = "" }, "new_po", "Choose the connected app"},
		{"poll too fast", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.PollMinutes = TriggerPoll, 1
		}, "new_po", "every 5 to 1440 minutes"},
		{"schedule missing", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.Kind = TriggerSchedule }, "new_po", "how often"},
		{"schedule both", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.Schedule = TriggerSchedule, &ScheduleSpec{EveryMinutes: 60, At: "09:00"}
		}, "new_po", "not both"},
		{"schedule too frequent", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.Schedule = TriggerSchedule, &ScheduleSpec{EveryMinutes: 1}
		}, "new_po", "at most every 5 minutes"},
		{"schedule bad clock", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.Schedule = TriggerSchedule, &ScheduleSpec{At: "25:00"}
		}, "new_po", "HH:MM"},
		{"schedule bad weekday", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.Schedule = TriggerSchedule, &ScheduleSpec{At: "09:00", Weekdays: []int{7}}
		}, "new_po", "Weekdays are 0"},
		{"schedule bad zone", KindAutomation, poAutomation, func(g *Graph) {
			tr := nodeByID(g, "new_po").Trigger
			tr.Kind, tr.Schedule = TriggerSchedule, &ScheduleSpec{At: "09:00", Timezone: "Mars/Olympus"}
		}, "new_po", "not a time zone"},
		{"item id not a field", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.ItemID = "nope" }, "new_po", "not one of this trigger's fields"},
		{"filter not boolean", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.Filter = "new_po.amount" }, "new_po", "yes/no formula"},
		{"filter sees only the item", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "new_po").Trigger.Filter = "shape.total > 1" }, "new_po", "does not name a value"},
		// Connector steps.
		{"create without connector", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Connector = nil }, "add_row", "Choose the connected app"},
		{"create without object", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Connector.Object = "" }, "add_row", "Choose what in"},
		{"create without values", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Values = nil }, "add_row", "Map at least one value"},
		{"update without match", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Type = NodeUpdate }, "add_row", "which record to update"},
		{"delete without match", KindAutomation, poAutomation, func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Type, n.Values = NodeDelete, nil
			n.Write.Idempotency = IdemStoreClaimed
			delete(nodeByID(g, "check_row").Expect, "Total")
		}, "add_row", "which record to delete"},
		{"call without operation", KindAutomation, poAutomation, func(g *Graph) {
			nodeByID(g, "add_row").Type = NodeCallAPI
		}, "add_row", "Name the microsoft_excel operation"},
		{"website without objective", KindAutomation, poAutomation, func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Type, n.Connector, n.Website = NodeUseWebsite, nil, &WebsiteSpec{StartURL: `"https://portal.example"`}
		}, "add_row", "starting address and what to do"},
		{"website write must use store claimed", KindAutomation, poAutomation, func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Type, n.Connector = NodeUseWebsite, nil
			n.Website = &WebsiteSpec{StartURL: `"https://portal.example"`, Objective: `"file " & new_po.po_number`}
			n.Write.Idempotency, n.Write.Key = IdemLookupBeforeCreate, ""
		}, "add_row", "uses store_claimed"},
		{"website start url type", KindAutomation, poAutomation, func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Type, n.Connector = NodeUseWebsite, nil
			n.Website = &WebsiteSpec{StartURL: "new_po.lines", Objective: `"x"`}
		}, "add_row", "This must be text"},
		// Write safety.
		{"write without a repeat strategy", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write = nil }, "add_row", "how a repeat of this write stays safe"},
		{"write without idempotency", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write.Idempotency = "" }, "add_row", "how a repeat of this write stays safe"},
		{"write bad idempotency", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write.Idempotency = "hope" }, "add_row", "not a repeat strategy"},
		{"repeat key not text", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write.Key = "new_po.lines" }, "add_row", "repeat key must be text"},
		{"too many notes", KindAutomation, poAutomation, func(g *Graph) { g.Notes = make([]Note, MaxNotes+1) }, "", "at most 100 notes"},
		{"effect unknown", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write.Effect = "explode" }, "add_row", "write or irreversible"},
		{"amount not a number", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "add_row").Write.Amount = "shape.title" }, "add_row", "amount must be a number"},
		{"write not verified", KindAutomation, poAutomation, func(g *Graph) {
			removeNode(g, "check_row")
			g.Edges = append(g.Edges, Edge{From: "add_row", To: "result"})
			nodeByID(g, "result").Values = map[string]string{"row_id": "add_row.id"}
		}, "add_row", "Add a Verify step"},
		{"call API POST is a write", KindAutomation, poAutomation, func(g *Graph) {
			g.Nodes = append(g.Nodes, Node{ID: "ping", Type: NodeCallAPI, Connector: &ConnectorSpec{Connector: "google_drive", Operation: "share"}})
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "check_row" })
			g.Edges = append(g.Edges, Edge{From: "check_row", To: "ping"}, Edge{From: "ping", To: "result"})
		}, "ping", "how a repeat of this write stays safe"},
		// Verify and undo.
		{"verify without target", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "check_row").Target = "" }, "check_row", "Choose the write this step checks"},
		{"verify targets a read", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "check_row").Target = "shape" }, "check_row", "not a write step"},
		{"verify before its write", KindAutomation, poAutomation, func(g *Graph) {
			g.Edges = []Edge{
				{From: "new_po", To: "shape"}, {From: "shape", To: "check_row"}, {From: "check_row", To: "sane"},
				{From: "sane", To: "add_row"}, {From: "add_row", To: "result"},
			}
			nodeByID(g, "result").Values = map[string]string{"row_id": "add_row.id"}
			nodeByID(g, "check_row").Expect = nil
		}, "check_row", "Place this check after"},
		{"undo targets a read", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "undo_row").Target = "shape" }, "undo_row", "nothing to take back"},
		{"undo bad operation", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "undo_row").Connector.Operation = "shred" }, "undo_row", "create, update, delete, or call"},
		{"undo unknown ref", KindAutomation, poAutomation, func(g *Graph) { nodeByID(g, "undo_row").Match["id"] = "result.row_id" }, "undo_row", "does not name a value"},
		// Other steps.
		{"wait unset", KindAction, loopAction, func(g *Graph) { nodeByID(g, "pause").Wait = nil }, "pause", "how long to wait"},
		{"wait both", KindAction, loopAction, func(g *Graph) { nodeByID(g, "pause").Wait = &WaitSpec{Minutes: 1, Until: `"2026-01-01"`} }, "pause", "not both"},
		{"wait too long", KindAction, loopAction, func(g *Graph) { nodeByID(g, "pause").Wait = &WaitSpec{Minutes: 600000} }, "pause", "between 1 minute and 1 year"},
		{"wait until number", KindAction, loopAction, func(g *Graph) { nodeByID(g, "pause").Wait = &WaitSpec{Until: "inputs.limit"} }, "pause", "needs a date"},
		{"use action without name", KindAction, loopAction, func(g *Graph) { nodeByID(g, "ask").Action = "" }, "ask", "Name the action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.base()
			tc.mutate(&g)
			r := Validate(tc.kind, g, Options{})
			if r.OK() {
				t.Fatalf("graph validated, want problem %q", tc.wantMsg)
			}
			for _, p := range r.Problems {
				if p.Severity == SeverityError && p.Node == tc.wantNode && strings.Contains(p.Message, tc.wantMsg) {
					return
				}
			}
			t.Fatalf("no error on node %q mentioning %q; got %+v", tc.wantNode, tc.wantMsg, r.Problems)
		})
	}
}

func TestValidateWarnings(t *testing.T) {
	cases := []struct {
		name    string
		kind    Kind
		base    func() Graph
		mutate  func(g *Graph)
		wantMsg string
	}{
		{"read with write settings", KindAutomation, poAutomation, func(g *Graph) {
			nodeByID(g, "shape").Write = &WriteSpec{Key: "new_po.po_number"}
		}, "only reads"},
		{"write can re-fire its own trigger", KindAutomation, poAutomation, func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Connector.Connector = "google_sheets"
			nodeByID(g, "undo_row").Connector.Connector = "google_sheets"
		}, "could start itself"},
		{"if leads nowhere", KindAction, loopAction, func(g *Graph) {
			g.Edges = slices.DeleteFunc(g.Edges, func(e Edge) bool { return e.From == "big" })
			removeNode(g, "ask")
			removeNode(g, "tally")
		}, "Neither branch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := tc.base()
			tc.mutate(&g)
			r := Validate(tc.kind, g, Options{})
			if !r.OK() {
				t.Fatalf("warning case has errors: %+v", r.Errors())
			}
			for _, p := range r.Problems {
				if p.Severity == SeverityWarning && strings.Contains(p.Message, tc.wantMsg) {
					return
				}
			}
			t.Fatalf("no warning mentioning %q; got %+v", tc.wantMsg, r.Problems)
		})
	}
}

func TestValidateWithCatalog(t *testing.T) {
	opts := Options{
		Objects: func(connector, object string) ([]Field, bool) {
			if connector == "microsoft_excel" && object == "rows" {
				return []Field{
					{Name: "PO", Type: TypeText, Required: true},
					{Name: "Title", Type: TypeText},
					{Name: "Total", Type: TypeNumber},
					{Name: "Approved", Type: TypeBoolean, Required: true},
				}, true
			}
			return nil, false
		},
		Connectors: func(id string) (bool, bool) {
			switch id {
			case "microsoft_excel", "google_sheets":
				return true, true
			case "procore":
				return false, true
			default:
				return false, false
			}
		},
	}
	cases := []struct {
		name    string
		mutate  func(g *Graph)
		wantMsg string
	}{
		{"required target unmapped", func(*Graph) {}, `"Approved" is required`},
		{"unknown target field", func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Values["Approved"] = "true"
			n.Values["Colour"] = `"red"`
		}, `has no field "Colour"`},
		{"type mismatch", func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Values["Approved"] = "true"
			n.Values["Total"] = "shape.title"
		}, `"Total" expects a number`},
		{"unknown object", func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Connector.Object = "sheets"
		}, `has no "sheets"`},
		{"coming soon connector", func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Connector.Connector = "procore"
		}, "isn't available yet"},
		{"unknown connector", func(g *Graph) {
			n := nodeByID(g, "add_row")
			n.Connector.Connector = "myspace"
		}, "not an app Shadway connects to"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := poAutomation()
			tc.mutate(&g)
			r := Validate(KindAutomation, g, opts)
			for _, p := range r.Errors() {
				if strings.Contains(p.Message, tc.wantMsg) {
					return
				}
			}
			t.Fatalf("no error mentioning %q; got %+v", tc.wantMsg, r.Problems)
		})
	}

	g := poAutomation()
	nodeByID(&g, "add_row").Values["Approved"] = "shape.total > 100"
	if r := Validate(KindAutomation, g, opts); !r.OK() {
		t.Fatalf("fully mapped graph has problems: %+v", r.Problems)
	}
}

func TestValidateIsDeterministic(t *testing.T) {
	g := poAutomation()
	nodeByID(&g, "shape").Values["a"] = "nope.x"
	nodeByID(&g, "shape").Values["b"] = "nada.y"
	nodeByID(&g, "add_row").Write = nil
	first, _ := json.Marshal(Validate(KindAutomation, g, Options{}))
	for range 20 {
		again, _ := json.Marshal(Validate(KindAutomation, g, Options{}))
		if string(again) != string(first) {
			t.Fatalf("problems differ between runs:\n%s\n%s", first, again)
		}
	}
}

func TestHash(t *testing.T) {
	base, err := Hash(poAutomation())
	if err != nil {
		t.Fatal(err)
	}
	if len(base) != 64 {
		t.Fatalf("hash %q is not 64 hex chars", base)
	}
	cases := []struct {
		name     string
		mutate   func(g *Graph)
		wantSame bool
	}{
		{"moving a node", func(g *Graph) { nodeByID(g, "shape").Position = &Position{X: 10, Y: 20} }, true},
		{"renaming a title", func(g *Graph) { nodeByID(g, "shape").Title = "Shape it" }, true},
		{"reordering nodes", func(g *Graph) { slices.Reverse(g.Nodes) }, true},
		{"reordering edges", func(g *Graph) { slices.Reverse(g.Edges) }, true},
		{"spelling the default port", func(g *Graph) { g.Edges[0].Port = PortNext }, true},
		{"changing a formula", func(g *Graph) { nodeByID(g, "shape").Values["total"] = "new_po.amount" }, false},
		{"changing the repeat key", func(g *Graph) { nodeByID(g, "add_row").Write.Key = "shape.title" }, false},
		{"adding a note", func(g *Graph) { g.Notes = []Note{{ID: "n1", Text: "Check with finance"}} }, true},
		{"changing the editor's wording", func(g *Graph) { nodeByID(g, "sane").UI = map[string]string{"compare": "0"} }, true},
		{"rewiring", func(g *Graph) { g.Edges[1].To = "add_row" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := poAutomation()
			tc.mutate(&g)
			got, err := Hash(g)
			if err != nil {
				t.Fatal(err)
			}
			if (got == base) != tc.wantSame {
				t.Errorf("hash same = %v, want %v", got == base, tc.wantSame)
			}
		})
	}
}

func TestParse(t *testing.T) {
	raw, err := json.Marshal(poAutomation())
	if err != nil {
		t.Fatal(err)
	}
	g, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(g.Nodes) != len(poAutomation().Nodes) {
		t.Fatalf("round trip lost nodes")
	}
	cases := []struct {
		name string
		raw  string
	}{
		{"unknown field", `{"nodes":[{"id":"a","type":"map","colour":"red"}],"edges":[]}`},
		{"not json", `{"nodes":`},
		{"trailing data", `{"nodes":[],"edges":[]} {}`},
		{"too big", `{"nodes":[` + strings.Repeat(" ", MaxGraphBytes) + `]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.raw)); err == nil {
				t.Fatal("Parse succeeded, want error")
			}
		})
	}
}

func TestSummarize(t *testing.T) {
	s := Summarize(KindAutomation, poAutomation())
	if s.Effect != EffectWrite {
		t.Errorf("Effect = %s, want write", s.Effect)
	}
	if len(s.Writes) != 1 {
		t.Fatalf("Writes = %+v, want one", s.Writes)
	}
	w := s.Writes[0]
	if w.Node != "add_row" || w.Idempotency != IdemExternalID ||
		!slices.Equal(w.VerifiedBy, []string{"check_row"}) || w.UndoneBy != "undo_row" || w.Connector != "microsoft_excel" {
		t.Errorf("write fact = %+v", w)
	}
	if !slices.Equal(s.Connectors, []string{"google_sheets", "microsoft_excel"}) {
		t.Errorf("Connectors = %v", s.Connectors)
	}
	wantOut := []Field{{Name: "ok", Type: TypeBoolean}, {Name: "row_id", Type: TypeText}}
	if !slices.Equal(s.Outputs, wantOut) {
		t.Errorf("Outputs = %+v, want %+v", s.Outputs, wantOut)
	}
	if s.Trigger == nil || s.Trigger.Kind != TriggerWebhook {
		t.Errorf("Trigger = %+v", s.Trigger)
	}

	g := poAutomation()
	nodeByID(&g, "add_row").Type = NodeDelete
	if got := Summarize(KindAutomation, g).Effect; got != EffectIrreversible {
		t.Errorf("delete effect = %s, want irreversible", got)
	}

	a := Summarize(KindAction, loopAction())
	if a.Effect != EffectRead || len(a.Writes) != 0 {
		t.Errorf("read-only action summary = %+v", a)
	}
	in, err := a.InputSchema()
	if err != nil {
		t.Fatal(err)
	}
	const wantIn = `{"additionalProperties":false,"properties":{"customer":{"type":"string"},"limit":{"type":"number"}},"required":["customer"],"type":"object"}`
	if string(in) != wantIn {
		t.Errorf("InputSchema = %s, want %s", in, wantIn)
	}
	out, err := a.OutputSchema()
	if err != nil {
		t.Fatal(err)
	}
	const wantOutSchema = `{"properties":{"count":{"type":"number"},"found":{"type":"boolean"}},"type":"object"}`
	if string(out) != wantOutSchema {
		t.Errorf("OutputSchema = %s, want %s", out, wantOutSchema)
	}
}

func TestScopeResolvesPaths(t *testing.T) {
	g := loopAction()
	v := &validator{kind: KindAction, g: g, byID: map[string]Node{}}
	if !v.structure() {
		t.Fatal("structure")
	}
	entry, _ := v.entry()
	v.acyclic()
	v.reachability(entry)
	v.loops()
	v.types()
	cases := []struct {
		node     string
		path     string
		want     FieldType
		wantSeen bool
	}{
		{"big", "each.item.amount", TypeNumber, true},
		{"big", "each.item", TypeRecord, true},
		{"big", "each.index", TypeNumber, true},
		{"big", "inputs", TypeRecord, true},
		{"big", "find.records", TypeList, true},
		{"big", "tally.seen", "", false},
		{"done", "each.count", TypeNumber, true},
		{"done", "each.item", "", false},
		{"done", "find.found", TypeBoolean, true},
		{"find", "each.count", "", false},
		{"tally", "inputs.customer.x", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.node+":"+tc.path, func(t *testing.T) {
			got, ok := v.scope(tc.node).LookupType(strings.Split(tc.path, "."))
			if ok != tc.wantSeen || got != tc.want {
				t.Errorf("LookupType = (%s, %v), want (%s, %v)", got, ok, tc.want, tc.wantSeen)
			}
		})
	}
}

func TestCodeOf(t *testing.T) {
	cases := []struct {
		err  error
		want Code
	}{
		{nil, ""},
		{Errorf(CodeRejected, "no"), CodeRejected},
		{&Error{Code: CodeNotFound, Message: "gone"}, CodeNotFound},
		{errString("boom"), CodeUnavailable},
	}
	for _, tc := range cases {
		if got := CodeOf(tc.err); got != tc.want {
			t.Errorf("CodeOf(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	if s := (Connection{ID: "conn_1", Handle: "hunter2"}).String(); strings.Contains(s, "hunter2") {
		t.Errorf("Connection.String leaks its handle: %s", s)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestStamp(t *testing.T) {
	facts := func(connector, object, op, operation string) (OperationFacts, bool) {
		switch {
		case connector == "microsoft_excel" && op == OpCreate:
			return OperationFacts{Effect: EffectTypeCreate, Strategy: IdemLookupBeforeCreate}, true
		case connector == "google_drive" && op == OpCall && operation == "share":
			return OperationFacts{Effect: EffectTypeChangeAccess, Strategy: IdemNatural}, true
		case connector == "google_calendar" && op == OpCall && operation == "free_busy":
			return OperationFacts{Effect: EffectTypeRead, Strategy: IdemNatural}, true
		}
		return OperationFacts{}, false
	}
	g := poAutomation()
	// The author's own claims about effect and strategy are overwritten.
	add := nodeByID(&g, "add_row")
	add.Connector.EffectType = EffectTypeRead
	g.Nodes = append(g.Nodes,
		Node{ID: "share", Type: NodeCallAPI, Connector: &ConnectorSpec{Connector: "google_drive", Operation: "share"}},
		Node{ID: "busy", Type: NodeCallAPI, Connector: &ConnectorSpec{Connector: "google_calendar", Operation: "free_busy", EffectType: EffectTypeSend}},
		Node{ID: "nope", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "unknown_app", Object: "x", EffectType: EffectTypeRead}},
	)
	Stamp(&g, facts)
	add = nodeByID(&g, "add_row")
	if add.Connector.EffectType != EffectTypeCreate || add.Write.Idempotency != IdemLookupBeforeCreate || add.Write.Key != "new_po.po_number" {
		t.Errorf("add_row = %+v %+v", add.Connector, add.Write)
	}
	if n := nodeByID(&g, "share"); n.Effect() != EffectTypeChangeAccess || !n.IsWrite() || n.Write.Idempotency != IdemNatural {
		t.Errorf("share = %+v %+v", n.Connector, n.Write)
	}
	if n := nodeByID(&g, "busy"); n.IsWrite() || n.Write != nil {
		t.Errorf("free_busy stamped as a write: %+v", n)
	}
	if n := nodeByID(&g, "nope"); n.Connector.EffectType != "" || !n.IsWrite() {
		t.Errorf("unknown operation kept an effect: %+v", n.Connector)
	}
}

func ptr[T any](v T) *T { return &v }

// A later step reads a look-up's first record by the fields the app's records
// carry, without the step declaring them; an object whose fields come from
// the account (a sheet's columns) lets any name through.
func TestLookUpRecordsCarryTheAppsFields(t *testing.T) {
	facts := func(connector, object, op, _ string) (OperationFacts, bool) {
		switch {
		case object == "attachment" && op == OpLookup:
			return OperationFacts{Effect: EffectTypeRead, Returns: map[string]FieldType{"filename": TypeText, "content_base64": TypeText}}, true
		case object == "file" && op == OpCreate:
			return OperationFacts{Effect: EffectTypeCreate, Strategy: IdemLookupBeforeCreate, Returns: map[string]FieldType{"web_url": TypeText}}, true
		case object == "row" && op == OpLookup:
			return OperationFacts{Effect: EffectTypeRead, Open: true}, true
		case op == OpCall:
			return OperationFacts{}, false
		}
		return OperationFacts{Effect: EffectTypeRead}, true
	}
	graph := func(object, read string) Graph {
		return Graph{
			Nodes: []Node{
				{ID: "inputs", Type: NodeInputs, Fields: []Field{{Name: "id", Type: TypeText, Required: true}}},
				{ID: "find", Type: NodeLookUp, Connector: &ConnectorSpec{Connector: "app", Object: object}, Match: map[string]string{"message_id": "inputs.id"}},
				{ID: "done", Type: NodeOutput, Values: map[string]string{"out": read}},
			},
			Edges: []Edge{{From: "inputs", To: "find"}, {From: "find", To: "done"}},
		}
	}
	cases := []struct {
		name   string
		object string
		read   string
		wantOK bool
	}{
		{name: "a field the records carry", object: "attachment", read: "find.filename", wantOK: true},
		{name: "a field they do not", object: "attachment", read: "find.subject"},
		{name: "a column of a sheet", object: "row", read: "find.Amount", wantOK: true},
	}
	// A create hands later steps the record it left.
	save := graph("attachment", "save.web_url")
	save.Nodes = append(save.Nodes[:2], Node{ID: "save", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "app", Object: "file"},
		Values: map[string]string{"name": "find.filename"}, Write: &WriteSpec{Key: "find.filename"}}, Node{ID: "check", Type: NodeVerify, Target: "save"}, save.Nodes[2])
	save.Edges = []Edge{{From: "inputs", To: "find"}, {From: "find", To: "save"}, {From: "save", To: "check"}, {From: "check", To: "done"}}
	Stamp(&save, facts)
	if r := Validate(KindAction, save, Options{Facts: facts}); !r.OK() {
		t.Fatalf("reading what a create left: %+v", r.Errors())
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Validate(KindAction, graph(tc.object, tc.read), Options{Facts: facts})
			if r.OK() != tc.wantOK {
				t.Fatalf("valid = %v, want %v: %+v", r.OK(), tc.wantOK, r.Errors())
			}
		})
	}
}

// A write's values are checked against what the app's operation takes: a
// file id where a list of attachments goes is refused at publish, not left
// to fail when the action runs.
func TestWriteValuesMatchWhatTheAppTakes(t *testing.T) {
	facts := func(_, object, op, _ string) (OperationFacts, bool) {
		switch {
		case object == "file" && op == OpLookup:
			return OperationFacts{Effect: EffectTypeRead, Returns: map[string]FieldType{"id": TypeText, "files": TypeList}}, true
		case object == "message" && op == OpCreate:
			return OperationFacts{Effect: EffectTypeSend, Strategy: IdemLookupBeforeCreate,
				Takes: map[string]FieldType{"to": TypeList, "body": TypeText, "attachments": TypeList}}, true
		}
		return OperationFacts{}, false
	}
	graph := func(attachments string) Graph {
		g := Graph{
			Nodes: []Node{
				{ID: "inputs", Type: NodeInputs, Fields: []Field{{Name: "to", Type: TypeList, Required: true}, {Name: "body", Type: TypeText, Required: true}}},
				{ID: "find", Type: NodeLookUp, Connector: &ConnectorSpec{Connector: "app", Object: "file"}},
				{ID: "send", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "app", Object: "message"},
					Values: map[string]string{"to": "inputs.to", "body": "inputs.body", "attachments": attachments}, Write: &WriteSpec{Key: "find.id"}},
				{ID: "check", Type: NodeVerify, Target: "send"},
			},
			Edges: []Edge{{From: "inputs", To: "find"}, {From: "find", To: "send"}, {From: "send", To: "check"}},
		}
		Stamp(&g, facts)
		return g
	}
	cases := []struct {
		name        string
		attachments string
		wantOK      bool
	}{
		{name: "the files a look-up found", attachments: "find.records", wantOK: true},
		{name: "a file id", attachments: "find.id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Validate(KindAction, graph(tc.attachments), Options{Facts: facts})
			if r.OK() != tc.wantOK {
				t.Fatalf("valid = %v, want %v: %+v", r.OK(), tc.wantOK, r.Errors())
			}
		})
	}
}

// Files attached from a look-up must have been read with their content.
func TestAttachedFilesAreReadWithTheirContent(t *testing.T) {
	facts := func(_, object, op, _ string) (OperationFacts, bool) {
		switch {
		case object == "file" && op == OpLookup:
			return OperationFacts{Effect: EffectTypeRead, ContentSwitch: "with_content", Returns: map[string]FieldType{"id": TypeText}}, true
		case object == "message" && op == OpCreate:
			return OperationFacts{Effect: EffectTypeSend, Strategy: IdemLookupBeforeCreate, Files: map[string]bool{"attachments": true},
				Takes: map[string]FieldType{"to": TypeAny, "attachments": TypeList}}, true
		}
		return OperationFacts{}, false
	}
	graph := func(find map[string]string) Graph {
		g := Graph{
			Nodes: []Node{
				{ID: "inputs", Type: NodeInputs, Fields: []Field{{Name: "to", Type: TypeText, Required: true}, {Name: "file", Type: TypeText, Required: true}}},
				{ID: "find", Type: NodeLookUp, Connector: &ConnectorSpec{Connector: "drive", Object: "file"}, Values: find},
				{ID: "send", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "mail", Object: "message"},
					Values: map[string]string{"to": "inputs.to", "attachments": "find.records"}, Write: &WriteSpec{Key: "inputs.file"}},
				{ID: "check", Type: NodeVerify, Target: "send"},
			},
			Edges: []Edge{{From: "inputs", To: "find"}, {From: "find", To: "send"}, {From: "send", To: "check"}},
		}
		Stamp(&g, facts)
		return g
	}
	cases := []struct {
		name   string
		find   map[string]string
		wantOK bool
	}{
		{name: "read with content", find: map[string]string{"file_id": "inputs.file", "with_content": "true"}, wantOK: true},
		{name: "read without", find: map[string]string{"file_id": "inputs.file"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Validate(KindAction, graph(tc.find), Options{Facts: facts})
			if r.OK() != tc.wantOK {
				t.Fatalf("valid = %v, want %v: %+v", r.OK(), tc.wantOK, r.Errors())
			}
		})
	}
}
