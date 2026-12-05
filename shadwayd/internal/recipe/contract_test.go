package recipe

import (
	"slices"
	"strings"
	"testing"
)

// renewalAction renews a vendor contract: it adds a row to the register with
// a fixed 12-month term and emails the vendor.
func renewalAction() Graph {
	return Graph{
		Nodes: []Node{
			{ID: "inputs", Type: NodeInputs, Fields: []Field{
				{Name: "vendor", Type: TypeText, Required: true}, {Name: "email", Type: TypeText, Required: true}, {Name: "amount", Type: TypeNumber},
			}},
			{ID: "row", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "sheets", Object: "row"},
				Values: map[string]string{"spreadsheet_id": `"ss-1"`, "sheet": `"Register"`, "values.Vendor": "inputs.vendor", "values.Term": "12"}},
			{ID: "check_row", Type: NodeVerify, Target: "row"},
			{ID: "tell", Type: NodeCreate, Connector: &ConnectorSpec{Connector: "gmail", Object: "message"},
				Values: map[string]string{"to": "inputs.email", "subject": `"Renewal of " & inputs.vendor`}},
			{ID: "check_tell", Type: NodeVerify, Target: "tell"},
			{ID: "done", Type: NodeOutput, Values: map[string]string{"row": "row.id"}},
		},
		Edges: []Edge{
			{From: "inputs", To: "row"}, {From: "row", To: "check_row"}, {From: "check_row", To: "tell"},
			{From: "tell", To: "check_tell"}, {From: "check_tell", To: "done"},
		},
		Contract: &ContractSpec{
			Preconditions: []Precondition{{Formula: `len(inputs.vendor) > 0`, Message: "Name the vendor."}},
			Guarantees:    []Guarantee{{Statement: "Renews for 12 months", Write: "row", Fields: []string{"values.Term"}}},
		},
	}
}

func renewalFacts(connector, object, op, operation string) (OperationFacts, bool) {
	switch {
	case connector == "sheets" && object == "row" && op == OpCreate:
		return OperationFacts{Effect: EffectTypeCreate, Strategy: IdemLookupBeforeCreate,
			Location: map[string]bool{"spreadsheet_id": true, "sheet": true}}, true
	case connector == "gmail" && object == "message" && op == OpCreate:
		return OperationFacts{Effect: EffectTypeSend, Strategy: IdemLookupBeforeCreate,
			Recipients: map[string]bool{"to": true}}, true
	}
	return OperationFacts{}, false
}

func stamped(g Graph) Graph {
	Stamp(&g, renewalFacts)
	return g
}

func contractHash(t *testing.T, g Graph) string {
	t.Helper()
	h, err := ContractOf(stamped(g), renewalFacts, nil).Hash()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestRenewalActionValidates(t *testing.T) {
	if r := Validate(KindAction, stamped(renewalAction()), Options{Facts: renewalFacts}); !r.OK() {
		t.Fatalf("problems: %+v", r.Errors())
	}
}

func TestContractDerivesEffects(t *testing.T) {
	c := ContractOf(stamped(renewalAction()), renewalFacts, nil)
	if !slices.Equal(c.Effects.Types, []EffectType{EffectTypeCreate, EffectTypeSend}) ||
		!c.Effects.ContactsPeople || !c.Effects.Irreversible || c.Effects.MovesMoney {
		t.Fatalf("effects = %+v", c.Effects)
	}
	if len(c.Guarantees) != 1 || c.Guarantees[0].Terms["values.Term"] != "12" {
		t.Fatalf("guarantees = %+v", c.Guarantees)
	}
	if len(c.Inputs) != 3 || len(c.Preconditions) != 1 {
		t.Fatalf("contract = %+v", c)
	}
}

func TestContractVersusImplementation(t *testing.T) {
	base := contractHash(t, renewalAction())
	cases := []struct {
		name     string
		mutate   func(g *Graph)
		contract bool
	}{
		{"moving the register to another sheet", func(g *Graph) { nodeByID(g, "row").Values["sheet"] = `"Public"` }, false},
		{"changing an unguaranteed mapping", func(g *Graph) { nodeByID(g, "tell").Values["subject"] = `"Renewed: " & inputs.vendor` }, false},
		{"renaming a step's title", func(g *Graph) { nodeByID(g, "row").Title = "Add to register" }, false},
		{"changing the fixed term", func(g *Graph) { nodeByID(g, "row").Values["values.Term"] = "36" }, true},
		{"rewording a guarantee", func(g *Graph) { g.Contract.Guarantees[0].Statement = "Renews for a year" }, true},
		{"accepting other inputs", func(g *Graph) { g.Contract.Preconditions[0].Formula = "true" }, true},
		{"adding an input", func(g *Graph) {
			n := nodeByID(g, "inputs")
			n.Fields = append(n.Fields, Field{Name: "note", Type: TypeText})
		}, true},
		{"moving money", func(g *Graph) { nodeByID(g, "row").Write = &WriteSpec{Amount: "inputs.amount"} }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := renewalAction()
			tc.mutate(&g)
			if changed := contractHash(t, g) != base; changed != tc.contract {
				t.Fatalf("contract changed = %v, want %v", changed, tc.contract)
			}
		})
	}
}

func TestContractProblems(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(g *Graph)
		wantMsg string
	}{
		{"fixed value no guarantee states", func(g *Graph) { g.Contract.Guarantees = nil }, `"values.Term" is always 12`},
		{"fixed recipient", func(g *Graph) { nodeByID(g, "tell").Values["to"] = `"legal@example.com"` }, `"to" is always`},
		{"guarantee on a read", func(g *Graph) { g.Contract.Guarantees[0].Write = "check_row" }, "can't carry a guarantee"},
		{"guarantee on a value the write doesn't set", func(g *Graph) { g.Contract.Guarantees[0].Fields = []string{"values.Term", "values.Owner"} }, `doesn't set "values.Owner"`},
		{"precondition that is not yes/no", func(g *Graph) { g.Contract.Preconditions[0].Formula = "inputs.vendor" }, "must be yes/no"},
		{"precondition that reads a step", func(g *Graph) { g.Contract.Preconditions[0].Formula = `row.id = ""` }, "does not name a value"},
		{"precondition without a message", func(g *Graph) { g.Contract.Preconditions[0].Message = "" }, "Say what is wrong"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := renewalAction()
			tc.mutate(&g)
			r := Validate(KindAction, stamped(g), Options{Facts: renewalFacts})
			for _, p := range r.Errors() {
				if strings.Contains(p.Message, tc.wantMsg) {
					return
				}
			}
			t.Fatalf("no error mentioning %q; got %+v", tc.wantMsg, r.Errors())
		})
	}
}
