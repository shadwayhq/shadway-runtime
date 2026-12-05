package recipebind

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/builtin"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
)

func TestEveryAppToolGeneratesAValidAction(t *testing.T) {
	reg, err := builtin.New(builtin.Options{Gates: rest.NewGates()})
	if err != nil {
		t.Fatal(err)
	}
	tools, err := AppTools(reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gmail.send", "drive.upload", "drive.share", "sheets.add_row", "calendar.reschedule", "outlook.free_busy", "gmail.search"} {
		if _, ok := tools[name]; !ok {
			t.Errorf("no tool %s", name)
		}
	}
	send := tools["gmail.send"]
	if send.Effect != recipe.EffectTypeSend || len(send.Graph.Nodes) != 4 {
		t.Fatalf("gmail.send = %+v", send)
	}
	if n, _ := send.Graph.Node(toolStep); n.Write == nil || n.Write.Idempotency != recipe.IdemLookupBeforeCreate {
		t.Fatalf("gmail.send step = %+v, want the connector's repeat strategy stamped", n)
	}
	if search := tools["gmail.search"]; search.Effect != recipe.EffectTypeRead || search.Graph.Nodes[1].IsWrite() {
		t.Fatalf("gmail.search = %+v", search)
	}
	if share := tools["drive.share"]; share.Effect != recipe.EffectTypeChangeAccess {
		t.Fatalf("drive.share effect = %s", share.Effect)
	}
}

func TestToolsWithinAJobsReach(t *testing.T) {
	tools := map[string]AppTool{
		"drive.find_file": {Name: "drive.find_file", Connector: "google_drive", Effect: recipe.EffectTypeRead},
		"drive.upload":    {Name: "drive.upload", Connector: "google_drive", Effect: recipe.EffectTypeCreate},
		"drive.share":     {Name: "drive.share", Connector: "google_drive", Effect: recipe.EffectTypeChangeAccess},
		"gmail.send":      {Name: "gmail.send", Connector: "google_gmail", Effect: recipe.EffectTypeSend},
	}
	got := ToolsWithin(tools, []string{"google_drive"}, []string{"create"})
	var names []string
	for _, t := range got {
		names = append(names, t.Name)
	}
	if len(names) != 2 || names[0] != "drive.find_file" || names[1] != "drive.upload" {
		t.Fatalf("tools = %v; want Drive reads and creates only", names)
	}
}
