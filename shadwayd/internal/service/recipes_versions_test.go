package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// renewal files a renewal row with a guaranteed fixed term.
func renewal(term, vendorFrom, sheet string) []byte {
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "vendor", Type: recipe.TypeText, Required: true}, {Name: "supplier", Type: recipe.TypeText}}},
			{ID: "row", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: "google_sheets", Object: "row"},
				Values: map[string]string{"sheet": sheet, "values.Vendor": vendorFrom, "values.Term": term},
				Write:  &recipe.WriteSpec{Idempotency: recipe.IdemLookupBeforeCreate}},
			{ID: "check", Type: recipe.NodeVerify, Target: "row"},
		},
		Edges:    []recipe.Edge{{From: "inputs", To: "row"}, {From: "row", To: "check"}},
		Contract: &recipe.ContractSpec{Guarantees: []recipe.Guarantee{{Statement: "Renews for the stated term", Write: "row", Fields: []string{"values.Term"}}}},
	}
	raw, _ := json.Marshal(g)
	return raw
}

func TestPublishNumbersContractAndImplementation(t *testing.T) {
	store, orgID, _ := routingWorkspace(t, 0)
	ctx := context.Background()
	s := NewRecipes(store, fixedClock{now: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)}, WithRecipeRuntime())
	publish := func(capID string, expected int32, graph []byte) storage.PublishedRevision {
		t.Helper()
		pub, err := s.publish(ctx, orgID, "live", publishRequest{
			CapabilityID: capID, Name: "legal.renew_contract", ExpectedRevision: expected,
			Kind: recipe.KindAction, Description: "Renew a vendor contract.", Graph: graph,
		})
		if err != nil {
			t.Fatalf("publish: %v", err)
		}
		return pub
	}
	versions := func(p storage.PublishedRevision) [2]int32 {
		return [2]int32{p.Revision.ContractVersion, p.Revision.ImplementationVersion}
	}

	first := publish("", 0, renewal("12", "inputs.vendor", `"Register"`))
	capID := first.Capability.ID
	steps := []struct {
		name  string
		graph []byte
		want  [2]int32
	}{
		{"moving to another sheet is a new implementation", renewal("12", "inputs.vendor", `"Public"`), [2]int32{1, 2}},
		{"mapping the vendor from another input is a new implementation", renewal("12", "inputs.supplier", `"Public"`), [2]int32{1, 3}},
		{"renewing for 36 months is a new contract", renewal("36", "inputs.supplier", `"Public"`), [2]int32{2, 1}},
		{"restoring the first graph returns to its contract", renewal("12", "inputs.vendor", `"Register"`), [2]int32{1, 4}},
	}
	if got := versions(first); got != [2]int32{1, 1} {
		t.Fatalf("first publish = %v, want 1.1", got)
	}
	rev := first.Capability.CurrentRevision
	for _, st := range steps {
		pub := publish(capID, rev, st.graph)
		if got := versions(pub); got != st.want {
			t.Fatalf("%s: versions = %v, want %v", st.name, got, st.want)
		}
		rev = pub.Capability.CurrentRevision
	}
	latest, err := store.LatestImplementation(ctx, capID, orgID, "live", 1)
	if err != nil || latest.ImplementationVersion != 4 || latest.Revision != rev {
		t.Fatalf("latest implementation of contract 1 = %+v, %v", latest, err)
	}
	two, err := store.LatestImplementation(ctx, capID, orgID, "live", 2)
	if err != nil || two.ImplementationVersion != 1 {
		t.Fatalf("latest implementation of contract 2 = %+v, %v", two, err)
	}
	var c recipe.Contract
	if err := json.Unmarshal(two.Contract, &c); err != nil || c.Guarantees[0].Terms["values.Term"] != "36" || len(two.Apps) != 1 {
		t.Fatalf("contract 2 = %+v, apps %v, %v", c, two.Apps, err)
	}
}
