package actionsbind

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/builtin"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type clock struct{}

func (clock) Now() time.Time { return time.Now().UTC() }

// workspace is a job with a reach over Drive and Sheets, and two published
// actions: one that files contracts there, and one that emails a vendor.
type workspace struct {
	t      *testing.T
	store  *storage.Store
	ch     *Channel
	orgID  string
	taskID string
	wake   int
}

func newWorkspace(t *testing.T, reach string) *workspace {
	t.Helper()
	dsn := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	orgID, mandateID := ids.New("org"), ids.New("mnd")
	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	authority := `{"capabilities":["actions.run"]` + reach + `}`
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,'Test Org','2026-08-12','{}')`, []any{orgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'file contracts','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test',$3,'{}',$4)`, []any{mandateID, orgID, authority, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1,$2,$3,'test',1,'running')`, []any{mandateID, mandateID, orgID}},
	} {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	w := &workspace{t: t, store: store, ch: NewChannel(store, nil, clock{}, nil), orgID: orgID, taskID: mandateID}
	w.publish("legal.file_contract", "File a signed contract in Drive and add it to the register.",
		[]recipe.EffectType{recipe.EffectTypeCreate}, []string{"google_drive", "google_sheets"})
	w.publish("vendors.email_vendor", "Email a vendor about their contract.",
		[]recipe.EffectType{recipe.EffectTypeSend}, []string{"google_gmail"})
	return w
}

// publish publishes an action with a contract whose effects and apps are
// given, so the channel's filters see exactly those.
func (w *workspace) publish(name, description string, effects []recipe.EffectType, apps []string) {
	w.t.Helper()
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "vendor", Type: recipe.TypeText, Required: true}}},
			{ID: "done", Type: recipe.NodeOutput, Values: map[string]string{"vendor": "inputs.vendor"}},
		},
		Edges:    []recipe.Edge{{From: "inputs", To: "done"}},
		Contract: &recipe.ContractSpec{Preconditions: []recipe.Precondition{{Formula: `inputs.vendor != "Blocked Ltd"`, Message: "That vendor is blocked."}}},
	}
	c := recipe.ContractOf(g, nil, nil)
	c.Effects.Types = effects
	contract, _ := json.Marshal(c)
	hash, _ := c.Hash()
	raw, _ := json.Marshal(g)
	graphHash, _ := recipe.Hash(g)
	if _, err := w.store.PublishGraphRevision(context.Background(), storage.NewGraphRevision{
		OrgID: w.orgID, Mode: "test", Name: name, ExecutionMode: "available", Description: description,
		Risk: "custom", Effect: "write", InputSchema: []byte(`{"type":"object","properties":{"vendor":{"type":"string"}}}`),
		OutputSchema: []byte(`{}`), Authorize: []byte(`{}`), Verify: "read_after_write", Idempotency: "reconcilable",
		SchemaHash: graphHash, Kind: "action", Graph: raw, GraphHash: graphHash,
		ContractHash: hash, Contract: contract, Apps: apps,
	}); err != nil {
		w.t.Fatalf("publish %s: %v", name, err)
	}
}

func (w *workspace) call(name string, params map[string]any) shadway.Result {
	w.t.Helper()
	w.wake++
	res, err := w.ch.Execute(context.Background(), shadway.Execution{
		Action: shadway.Action{Name: name, Params: params}, IdempotencyKey: fmt.Sprintf("exec:%s:%d:0", w.taskID, w.wake),
	})
	if err != nil {
		w.t.Fatalf("%s: %v", name, err)
	}
	return res
}

func found(res shadway.Result) []string {
	var names []string
	list, _ := res.Output["actions"].([]any)
	for _, a := range list {
		names = append(names, a.(map[string]any)["action"].(string))
	}
	return names
}

const driveAndSheets = `,"reach":{"apps":["google_drive","google_sheets"],"effects":["read","create","modify"]}`

func TestAJobFindsAddsAndRunsAnAction(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)

	// Search shows only actions within the job's reach: emailing a vendor
	// needs Gmail and sends, neither of which the job may do.
	res := w.call(ActionSearch, map[string]any{"query": "file the signed contract"})
	if !res.OK || !slices.Equal(found(res), []string{"legal.file_contract"}) {
		t.Fatalf("search = %+v", res)
	}
	// A precondition the known values fail leaves the action out.
	if got := found(w.call(ActionSearch, map[string]any{"query": "file contract", "known": map[string]any{"vendor": "Blocked Ltd"}})); len(got) != 0 {
		t.Fatalf("search with a failing precondition = %v, want none", got)
	}

	if res := w.call(ActionAdd, map[string]any{"action": "vendors.email_vendor"}); res.OK || res.Err != ErrCodeOutsideReach {
		t.Fatalf("adding an action outside reach = %+v, want refused", res)
	}
	if res := w.call(ActionAdd, map[string]any{"action": "legal.file_contract"}); !res.OK || res.Output["contract_version"] != 1.0 {
		t.Fatalf("add = %+v", res)
	}

	// The added action is one of the job's tools from now on, run as
	// actions.run under its own name.
	tools, err := w.store.TaskCapabilityTools(context.Background(), w.taskID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(tools, func(tl storage.CapabilityTool) bool { return tl.Name == "legal.file_contract" })
	if i < 0 || tools[i].Via != ActionRun || tools[i].Execution != shadway.ExecutionOperation {
		t.Fatalf("tools = %+v", tools)
	}

	res = w.call(ActionRun, map[string]any{"action": "legal.file_contract", "inputs": map[string]any{"vendor": "Acme"}})
	if !res.OK || res.Operation == nil {
		t.Fatalf("run = %+v", res)
	}
	op, err := w.store.GetOperation(context.Background(), res.Operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	var bounds struct {
		Nesting struct {
			GrantedBy string `json:"granted_by"`
		} `json:"nesting"`
	}
	if json.Unmarshal(op.Bounds, &bounds) != nil || bounds.Nesting.GrantedBy != ActionRun {
		t.Fatalf("firing bounds = %s; its writes must be covered by the actions.run grant", op.Bounds)
	}

	if res := w.call(ActionRun, map[string]any{"action": "vendors.email_vendor"}); res.OK || res.Err != ErrCodeNotAdded {
		t.Fatalf("running an action the job never added = %+v, want refused", res)
	}
}

func TestAJobKeepsItsContractUntilItAdopts(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	if res := w.call(ActionAdd, map[string]any{"action": "legal.file_contract"}); !res.OK {
		t.Fatalf("add = %+v", res)
	}
	// A new contract: the action now also modifies records.
	head, err := w.store.GetCapabilityByName(context.Background(), "legal.file_contract", w.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	g := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{{Name: "vendor", Type: recipe.TypeText, Required: true}, {Name: "term", Type: recipe.TypeNumber}}},
			{ID: "done", Type: recipe.NodeOutput, Values: map[string]string{"vendor": "inputs.vendor"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "done"}},
	}
	c := recipe.ContractOf(g, nil, nil)
	c.Effects.Types = []recipe.EffectType{recipe.EffectTypeCreate, recipe.EffectTypeModify}
	contract, _ := json.Marshal(c)
	hash, _ := c.Hash()
	raw, _ := json.Marshal(g)
	graphHash, _ := recipe.Hash(g)
	if _, err := w.store.PublishGraphRevision(context.Background(), storage.NewGraphRevision{
		OrgID: w.orgID, Mode: "test", CapabilityID: head.ID, Name: head.Name, ExpectedRevision: head.CurrentRevision,
		ExecutionMode: "available", Description: "File a signed contract and update its term.", Risk: "custom", Effect: "write",
		InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`), Authorize: []byte(`{}`), Verify: "read_after_write", Idempotency: "reconcilable",
		SchemaHash: graphHash, Kind: "action", Graph: raw, GraphHash: graphHash, ContractHash: hash, Contract: contract,
		Apps: []string{"google_drive"},
	}); err != nil {
		t.Fatal(err)
	}

	res := w.call(ActionSearch, map[string]any{"query": "file contract"})
	list, _ := res.Output["actions"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["your_contract_version"] != 1.0 || list[0].(map[string]any)["contract_version"] != 2.0 {
		t.Fatalf("search = %+v; want the newer contract shown beside the job's own", res.Output)
	}
	have, _ := w.store.TaskActions(context.Background(), w.taskID)
	if len(have) != 1 || have[0].Revision.ContractVersion != 1 {
		t.Fatalf("the job moved contracts on its own: %+v", have)
	}
	if res := w.call(ActionAdopt, map[string]any{"action": "legal.file_contract", "contract_version": 2.0}); !res.OK {
		t.Fatalf("adopt = %+v", res)
	}
	have, _ = w.store.TaskActions(context.Background(), w.taskID)
	if len(have) != 1 || have[0].Revision.ContractVersion != 2 {
		t.Fatalf("after adopting = %+v", have)
	}
}

func TestAJobWithNoReachFindsNothing(t *testing.T) {
	w := newWorkspace(t, "")
	if got := found(w.call(ActionSearch, map[string]any{"query": "file contract"})); len(got) != 0 {
		t.Fatalf("search = %v, want none for a job that may change no app", got)
	}
}

func TestAJobUsesTheAppToolsItsReachCovers(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	reg, err := builtin.New(builtin.Options{Gates: rest.NewGates()})
	if err != nil {
		t.Fatal(err)
	}
	apps, err := recipebind.AppTools(reg)
	if err != nil {
		t.Fatal(err)
	}
	w.ch = NewChannel(w.store, nil, clock{}, apps)
	w.store.SetToolProvider(w.ch.AppTools)
	t.Cleanup(func() { w.store.SetToolProvider(nil) })

	tools, err := w.store.TaskCapabilityTools(context.Background(), w.taskID)
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string) bool {
		return slices.ContainsFunc(tools, func(tl storage.CapabilityTool) bool { return tl.Name == name && tl.Via == ActionRun })
	}
	if !has("drive.upload") || !has("sheets.add_row") || !has("drive.find_file") {
		t.Fatalf("tools = %+v; want Drive and Sheets reads and creates", tools)
	}
	if has("drive.share") || has("gmail.send") {
		t.Fatalf("tools = %+v; sharing and email are outside the job's reach", tools)
	}

	if res := w.call(ActionRun, map[string]any{"action": "drive.share", "inputs": map[string]any{"file_id": "f1", "email": "x@example.com"}}); res.OK || res.Err != ErrCodeOutsideReach {
		t.Fatalf("drive.share = %+v, want refused as outside reach", res)
	}
	res := w.call(ActionRun, map[string]any{"action": "drive.upload", "inputs": map[string]any{"name": "MSA.pdf", "content_text": "signed"}})
	if !res.OK || res.Operation == nil {
		t.Fatalf("drive.upload = %+v", res)
	}
	firing, err := w.store.GetRecipeFiring(context.Background(), res.Operation.ID)
	if err != nil || len(firing.Graph) == 0 || firing.CapabilityRevisionID != "" || firing.CapabilityName != "drive.upload" {
		t.Fatalf("firing = %+v, %v; want the generated graph it runs", firing, err)
	}
}

// feed is what the job's feed says about its actions, oldest first: the
// event type and the action's name and revision.
func (w *workspace) feed() []string {
	w.t.Helper()
	evs, err := w.store.ListEvents(context.Background(), w.orgID, "test",
		storage.EventFilter{Types: []string{"action.made", "action.used"}, Mandate: w.taskID}, 50, nil, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for i := len(evs) - 1; i >= 0; i-- {
		var d struct {
			Action storage.JobAction `json:"action"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			w.t.Fatal(err)
		}
		line := fmt.Sprintf("%s %s r%d", evs[i].Type, d.Action.Name, d.Action.Revision)
		if d.Action.PreviousRevision != nil {
			line += fmt.Sprintf(" from r%d", *d.Action.PreviousRevision)
		}
		out = append(out, line)
	}
	return out
}

func TestAJobsFeedSaysWhichVersionOfAnActionItRuns(t *testing.T) {
	w := newWorkspace(t, driveAndSheets)
	if res := w.call(ActionAdd, map[string]any{"action": "legal.file_contract"}); !res.OK {
		t.Fatalf("add = %+v", res)
	}
	run := func() {
		t.Helper()
		if res := w.call(ActionRun, map[string]any{"action": "legal.file_contract", "inputs": map[string]any{"vendor": "Acme"}}); !res.OK {
			t.Fatalf("run = %+v", res)
		}
	}
	// The first run says so; running the same version again says nothing.
	run()
	run()
	// A new implementation of the same contract: the job picks it up on its
	// next run, and the feed says it moved.
	head, err := w.store.GetCapabilityByName(context.Background(), "legal.file_contract", w.orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	cur, err := w.store.GetCapabilityRevision(context.Background(), head.ID, w.orgID, "test", head.CurrentRevision)
	if err != nil {
		t.Fatal(err)
	}
	var g recipe.Graph
	if err := json.Unmarshal(cur.Graph, &g); err != nil {
		t.Fatal(err)
	}
	g.Nodes[1].Values["vendor"] = `upper(inputs.vendor)`
	raw, _ := json.Marshal(g)
	graphHash, _ := recipe.Hash(g)
	if _, err := w.store.PublishGraphRevision(context.Background(), storage.NewGraphRevision{
		OrgID: w.orgID, Mode: "test", CapabilityID: head.ID, Name: head.Name, ExpectedRevision: head.CurrentRevision,
		ExecutionMode: "available", Description: cur.Description, Risk: "custom", Effect: "write",
		InputSchema: cur.InputSchema, OutputSchema: cur.OutputSchema, Authorize: cur.Authorize, Verify: "read_after_write", Idempotency: "reconcilable",
		SchemaHash: graphHash, Kind: "action", Graph: raw, GraphHash: graphHash, ContractHash: cur.ContractHash, Contract: cur.Contract, Apps: cur.Apps,
	}); err != nil {
		t.Fatal(err)
	}
	run()
	want := []string{"action.used legal.file_contract r1", "action.used legal.file_contract r2 from r1"}
	if got := w.feed(); !slices.Equal(got, want) {
		t.Fatalf("feed = %v, want %v", got, want)
	}
}
