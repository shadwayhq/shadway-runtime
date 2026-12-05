package author

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sheets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

type clock struct{}

func (clock) Now() time.Time { return time.Now().UTC() }

// script is a model that replies with its tool calls in order and records
// every request it was sent.
type script struct {
	mu      sync.Mutex
	replies []modeldriver.Completion
	reqs    []modeldriver.Request
	// fails answers the first calls with these errors before the replies.
	fails []error
}

// Plan answers from the script. Like the deployed admission decorator, it
// refuses a call that names no workspace.
func (s *script) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if id, ok := admission.IdentityFrom(ctx); !ok || id.OrgID == "" {
		return modeldriver.Completion{}, errors.New("model call has no admission identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.fails) > 0 {
		err := s.fails[0]
		s.fails = s.fails[1:]
		return modeldriver.Completion{}, err
	}
	s.reqs = append(s.reqs, req)
	if len(s.reqs) > len(s.replies) {
		return modeldriver.Completion{}, nil
	}
	return s.replies[len(s.reqs)-1], nil
}

// lastSaid is the last message the author sent the model.
func (s *script) lastSaid() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	msgs := s.reqs[len(s.reqs)-1].Messages
	return msgs[len(msgs)-1].Content
}

func reply(tool string, input any) modeldriver.Completion {
	raw, err := json.Marshal(input)
	if err != nil {
		panic(err)
	}
	return modeldriver.Completion{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{{ID: "c1", Name: tool, Input: raw}}}
}

func propose(name, description string, graph map[string]any) modeldriver.Completion {
	return reply(toolPropose, map[string]any{
		"name": name, "title": "Register a contract", "description": description, "graph": graph,
		"summary": "Adds a contract to the register.",
	})
}

// register adds a contract to a fixed register sheet. Without the Verify
// step it fails the hard checks.
func register(verified bool, sheet string) map[string]any {
	nodes := []map[string]any{
		{"id": "inputs", "type": "inputs", "fields": []map[string]any{
			{"name": "vendor", "type": "text", "required": true},
			{"name": "contract_id", "type": "text", "required": true},
		}},
		{"id": "add", "type": "create", "connector": map[string]any{"connector": sheets.ID, "object": "row"},
			"values": map[string]any{
				"spreadsheet_id": `"ss-1"`, "sheet": sheet, "idempotency_column": `"Shadway ID"`,
				"values.Vendor": "inputs.vendor", "values.Contract": "inputs.contract_id",
			},
			"write": map[string]any{"key": "inputs.contract_id"}},
	}
	edges := []map[string]any{{"from": "inputs", "to": "add"}}
	if verified {
		nodes = append(nodes, map[string]any{"id": "check_add", "type": "verify", "target": "add"})
		edges = append(edges, map[string]any{"from": "add", "to": "check_add"})
	}
	return map[string]any{"nodes": nodes, "edges": edges}
}

// judge answers every question yes, except general_inputs, which takes the
// next of its answers on each call.
type judge struct {
	mu      sync.Mutex
	general []float64
	calls   int
}

func (j *judge) Judge(_ context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.calls++
	out := shadway.Judgment{Source: shadway.JudgmentSource("model")}
	for _, q := range req.Questions {
		yes := 0.95
		if q.ID == "general_inputs" && len(j.general) > 0 {
			yes, j.general = j.general[0], j.general[1:]
		}
		out.Answers = append(out.Answers, shadway.Answer{QuestionID: q.ID, Kind: q.Kind, Yes: yes, Confidence: 0.9})
	}
	return out, nil
}

type env struct {
	t       *testing.T
	store   *storage.Store
	recipes *service.Recipes
	orgID   string
	actorID string
}

func newEnv(t *testing.T) *env {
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
	orgID, actorID := ids.New("org"), ids.New("act")
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,'Test Org','2026-08-12','{}')`, []any{orgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','human','Ana')`, []any{actorID, orgID}},
	} {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	reg, err := connectors.NewRegistry([]connectors.Connector{sheets.New(google.Options{})}, nil)
	if err != nil {
		t.Fatal(err)
	}
	recipes := service.NewRecipes(store, clock{}, service.WithRecipeRuntime(),
		service.WithRecipeConnectors(recipebind.Connectors(reg), recipebind.Facts(reg)))
	return &env{t: t, store: store, recipes: recipes, orgID: orgID, actorID: actorID}
}

func (e *env) author(s *script, j shadway.Judge) *Author {
	e.t.Helper()
	models := modeldriver.NewRegistry()
	models.Register("scripted", s)
	reg, err := connectors.NewRegistry([]connectors.Connector{sheets.New(google.Options{})}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	apps := []App{describe(reg.List()[0])}
	a, err := New(Deps{
		Store: e.store, Recipes: e.recipes, Models: models, Model: "scripted/m", Judge: j,
		Apps: func(context.Context, string, string) ([]App, error) { return apps, nil },
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) make(a *Author, task string) Result {
	e.t.Helper()
	res, err := a.Author(context.Background(), Request{OrgID: e.orgID, Mode: "test", Task: task, Why: "The job files contracts.", ActorID: e.actorID})
	if err != nil {
		e.t.Fatalf("author: %v", err)
	}
	return res
}

func TestAuthorFixesWhatTheChecksFoundThenPublishes(t *testing.T) {
	e := newEnv(t)
	s := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(false, `"Register"`)),
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}
	res := e.make(e.author(s, nil), "add each signed contract to the register")

	if !res.Published || res.Name != "legal.register_contract" || res.Summary == "" {
		t.Fatalf("result = %+v, want the action published", res)
	}
	if v := res.Revision.Revision; v.ContractVersion != 1 || v.ImplementationVersion != 1 {
		t.Fatalf("versions = %d.%d, want 1.1", v.ContractVersion, v.ImplementationVersion)
	}
	if len(s.reqs) != 2 {
		t.Fatalf("model asked %d times, want 2", len(s.reqs))
	}
	if said := s.lastSaid(); !strings.Contains(said, "It was not published") || !strings.Contains(strings.ToLower(said), "verify") {
		t.Fatalf("feedback = %q, want the missing Verify step named", said)
	}
	first := s.reqs[0].Messages[0].Content
	if !strings.Contains(first, "add each signed contract to the register") || !strings.Contains(first, `"location":true`) {
		t.Fatalf("prompt = %q, want the task and the apps with their location fields", first)
	}
}

func TestJudgeRejectsOnlyAConfidentNo(t *testing.T) {
	e := newEnv(t)
	// A confident no on the first proposal, then an unsure answer, which does
	// not reject.
	j := &judge{general: []float64{0.1, 0.5}}
	s := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}
	res := e.make(e.author(s, j), "register contracts")
	if !res.Published || len(s.reqs) != 2 {
		t.Fatalf("published = %v after %d proposals, want published on the second", res.Published, len(s.reqs))
	}
	if said := s.lastSaid(); !strings.Contains(said, "fixed to one case") {
		t.Fatalf("feedback = %q, want the judge's reason", said)
	}
}

func TestAuthorGivesUp(t *testing.T) {
	e := newEnv(t)
	s := &script{replies: []modeldriver.Completion{reply(toolGiveUp, map[string]any{"reason": "Renaming one file is not a reusable task."})}}
	res := e.make(e.author(s, nil), "rename contract.pdf to acme.pdf")
	if res.Published || res.Reason != "Renaming one file is not a reusable task." {
		t.Fatalf("result = %+v, want the model's reason and nothing published", res)
	}
	cands, err := e.store.ActionCandidates(context.Background(), e.orgID, "test", "", 0)
	if err != nil || len(cands) != 0 {
		t.Fatalf("actions = %v, %v; want none", cands, err)
	}
}

func TestATakenNameIsFedBack(t *testing.T) {
	e := newEnv(t)
	first := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}
	e.make(e.author(first, nil), "register contracts")

	second := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the public register.", register(true, `"Public"`)),
		propose("legal.register_public_contract", "Add a signed contract to the public register.", register(true, `"Public"`)),
	}}
	res := e.make(e.author(second, nil), "register public contracts")
	if !res.Published || res.Name != "legal.register_public_contract" {
		t.Fatalf("result = %+v, want the second name published", res)
	}
	if said := second.lastSaid(); !strings.Contains(said, "already exists") {
		t.Fatalf("feedback = %q, want the taken name explained", said)
	}
	// The workspace's existing action was offered for reuse.
	if p := second.reqs[0].Messages[0].Content; !strings.Contains(p, "legal.register_contract") {
		t.Fatalf("prompt = %q, want existing actions listed", p)
	}
}

func TestAChangeKeepsTheActionAndReadsItsGraph(t *testing.T) {
	e := newEnv(t)
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")

	// The model renames it; a change keeps the action's name.
	s := &script{replies: []modeldriver.Completion{
		propose("legal.something_else", "Add a signed contract to the public register.", register(true, `"Public"`)),
	}}
	res, err := e.author(s, nil).Author(context.Background(), Request{
		OrgID: e.orgID, Mode: "test", Task: "use the Public sheet", CapabilityID: made.Revision.Capability.ID, ActorID: e.actorID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Published || res.Name != "legal.register_contract" {
		t.Fatalf("result = %+v, want the same action changed", res)
	}
	if v := res.Revision.Revision; v.ContractVersion != 1 || v.ImplementationVersion != 2 {
		t.Fatalf("versions = %d.%d, want 1.2: a new sheet is how the action works", v.ContractVersion, v.ImplementationVersion)
	}
	if p := s.reqs[0].Messages[0].Content; !strings.Contains(p, `Change the action "legal.register_contract"`) || !strings.Contains(p, `\"Register\"`) {
		t.Fatalf("prompt = %q, want the current graph", p)
	}
}

// A reply cut off at the output limit is one failed try; the next whole
// proposal is published.
func TestACutOffReplyIsTriedAgain(t *testing.T) {
	e := newEnv(t)
	s := &script{
		fails: []error{&modeldriver.Error{Class: modeldriver.ClassMalformedResponse, Message: "tool call propose: arguments are not valid JSON"}},
		replies: []modeldriver.Completion{
			propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
		},
	}
	res := e.make(e.author(s, nil), "add each signed contract to the register")
	if !res.Published {
		t.Fatalf("result = %+v, want published after the cut-off reply", res)
	}
	if said := s.reqs[0].Messages[0].Content; !strings.Contains(said, "cut off") {
		t.Fatalf("retry prompt = %q, want the cut-off named", said)
	}
}

// A request the vendor refuses outright is not retried.
func TestARefusedModelCallEndsTheRequest(t *testing.T) {
	e := newEnv(t)
	s := &script{fails: []error{&modeldriver.Error{Class: modeldriver.ClassInvalidRequest, Message: "prompt too long"}}}
	if _, err := e.author(s, nil).Author(context.Background(), Request{OrgID: e.orgID, Mode: "test", Task: "x", ActorID: e.actorID}); err == nil {
		t.Fatal("a refused call was retried")
	}
}

// A new action that only runs one the workspace has is a copy; the author
// is told to name the existing one instead.
func TestACopyOfAnExistingActionIsRefused(t *testing.T) {
	e := newEnv(t)
	e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	wrapper := map[string]any{
		"nodes": []map[string]any{
			{"id": "inputs", "type": "inputs", "fields": []map[string]any{
				{"name": "vendor", "type": "text", "required": true}, {"name": "contract_id", "type": "text", "required": true},
			}},
			{"id": "run", "type": "use_action", "action": "legal.register_contract", "values": map[string]any{"vendor": "inputs.vendor", "contract_id": "inputs.contract_id"}},
		},
		"edges": []map[string]any{{"from": "inputs", "to": "run"}},
	}
	s := &script{replies: []modeldriver.Completion{
		propose("legal.file_contract", "Add a signed contract to the register.", wrapper),
		reply(toolGiveUp, map[string]any{"reason": "legal.register_contract already does this."}),
	}}
	res := e.make(e.author(s, nil), "file signed contracts in the register")
	if res.Published || !strings.Contains(s.lastSaid(), "already does this task") {
		t.Fatalf("result = %+v, feedback %q; want the copy refused", res, s.lastSaid())
	}
}

// An archived action keeps its name; asked for the task again, the author
// is told to choose another name, not to reuse the archived one.
func TestAnArchivedNameIsNotAnActionToReuse(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	made := e.make(e.author(&script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}, nil), "register contracts")
	if _, err := e.store.ArchiveCapability(ctx, made.Revision.Capability.ID, e.orgID, "test", nil); err != nil {
		t.Fatal(err)
	}
	s := &script{replies: []modeldriver.Completion{
		propose("legal.register_contract", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
		propose("legal.add_contract_to_register", "Add a signed contract to the contracts register.", register(true, `"Register"`)),
	}}
	res := e.make(e.author(s, nil), "register contracts")
	if !res.Published || res.Name != "legal.add_contract_to_register" {
		t.Fatalf("result = %+v, want a new action under another name", res)
	}
	if said := s.reqs[1].Messages[len(s.reqs[1].Messages)-1].Content; !strings.Contains(said, "archived") {
		t.Fatalf("feedback = %q, want the archived name named", said)
	}
}
