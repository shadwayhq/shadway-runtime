package recipebind

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeRegistry is the test stand-in for the connector framework: a table
// connector whose rows live in memory. Writes are keyed by the idempotency
// key, so a repeated key is visible, and a hook can simulate a crash right
// after a write lands.
type fakeRegistry struct {
	mu        sync.Mutex
	rows      map[string]map[string]any // by id
	byKey     map[string]string         // idempotency key -> row id
	doCalls   map[string]int            // idempotency key -> writes sent
	reads     int
	lookup    []any
	afterDo   func(key string)
	failWrite recipe.Code
	failOnce  bool
	nextID    int
	verifyErr error
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{rows: map[string]map[string]any{}, byKey: map[string]string{}, doCalls: map[string]int{}}
}

func (f *fakeRegistry) Get(id string) (recipe.Connector, bool) {
	if id == "sheets" || id == "excel" {
		return fakeConnector{f: f, id: id}, true
	}
	return nil, false
}

func (f *fakeRegistry) List() []recipe.Manifest {
	return []recipe.Manifest{{ID: "sheets", Status: recipe.StatusAvailable}, {ID: "excel", Status: recipe.StatusAvailable}}
}

func (f *fakeRegistry) calls(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doCalls[key]
}

func (f *fakeRegistry) totalWrites() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.doCalls {
		n += c
	}
	return n
}

type fakeConnector struct {
	f  *fakeRegistry
	id string
}

func (c fakeConnector) Manifest() recipe.Manifest {
	return recipe.Manifest{ID: c.id, Status: recipe.StatusAvailable}
}

func (c fakeConnector) Metadata(context.Context, recipe.Connection, recipe.Scope) (recipe.Catalog, error) {
	return recipe.Catalog{}, nil
}

func (c fakeConnector) Do(_ context.Context, _ recipe.Connection, req recipe.Request) (recipe.Response, error) {
	f := c.f
	f.mu.Lock()
	if req.Operation == recipe.OpLookup {
		f.reads++
		out := recipe.Response{Output: map[string]any{"records": f.lookup}}
		f.mu.Unlock()
		return out, nil
	}
	f.doCalls[req.IdempotencyKey]++
	if f.failWrite != "" {
		code := f.failWrite
		if f.failOnce {
			f.failWrite = ""
		}
		f.mu.Unlock()
		return recipe.Response{}, recipe.Errorf(code, "the table said no")
	}
	id, seen := f.byKey[req.IdempotencyKey]
	if !seen {
		f.nextID++
		id = fmt.Sprintf("row-%d", f.nextID)
		f.byKey[req.IdempotencyKey] = id
		row := map[string]any{"id": id}
		values, nested := req.Params["values"].(map[string]any)
		if !nested {
			values = req.Params
		}
		for k, v := range values {
			row[k] = v
		}
		if req.Operation == recipe.OpDelete {
			delete(f.rows, fmt.Sprint(req.Params["id"]))
		} else {
			f.rows[id] = row
		}
	}
	hook := f.afterDo
	f.mu.Unlock()
	if hook != nil {
		hook(req.IdempotencyKey)
	}
	return recipe.Response{Output: map[string]any{"id": id}}, nil
}

func (c fakeConnector) Verify(_ context.Context, _ recipe.Connection, req recipe.Request, prior recipe.Response) (recipe.Observation, error) {
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.verifyErr != nil {
		return recipe.Observation{}, f.verifyErr
	}
	id, _ := prior.Output["id"].(string)
	if id == "" && req.IdempotencyKey != "" {
		id = f.byKey[req.IdempotencyKey]
	}
	row, ok := f.rows[id]
	if !ok {
		return recipe.Observation{Applied: false}, nil
	}
	return recipe.Observation{Applied: true, Fields: copyMap(row)}, nil
}

type fakeConnections struct{}

func (fakeConnections) Open(_ context.Context, req ConnectionRequest) (recipe.Connection, error) {
	return recipe.Connection{ID: "conn_" + req.ConnectorID, OrgID: req.OrgID, Mode: req.Mode, ConnectorID: req.ConnectorID}, nil
}

// fakeAuthority grants the recipe capability as the parent action and lets
// every step's effect ride on it.
type fakeAuthority struct {
	capability string
	revoked    bool
}

func (a fakeAuthority) Check(context.Context, string) (operation.Authority, error) {
	if a.revoked {
		return operation.Authority{Revoked: true}, nil
	}
	return operation.Authority{Runnable: true, Version: 1}, nil
}

func (a fakeAuthority) Authorize(context.Context, string) (shadway.Mandate, gateway.State, error) {
	ns := (shadway.Action{Name: a.capability}).Capability()
	return shadway.Mandate{
		ID: "mnd_test", Version: 1, Capabilities: []string{ns},
		Allow:     []shadway.Rule{{ID: "grant", Action: a.capability}},
		Limits:    shadway.Limits{MaxSpendMinor: harnessSpendCap},
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, gateway.State{}, nil
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// harnessClock reads the harness's controlled time, so a Wait's deadline and
// the lease sweep agree on what "now" is.
type harnessClock struct{ h *harness }

func (c harnessClock) Now() time.Time { return c.h.clock }

func testStore(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	s, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// seedTask inserts the tenant chain a firing hangs off and returns its ids.
func seedTask(t *testing.T) (orgID, mandateID, taskID string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("seed connect: %v", err)
	}
	defer conn.Close(ctx)
	orgID, mandateID = ids.New("org"), ids.New("mnd")
	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	taskID = mandateID
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,'Test Org','2026-08-12','{}')`, []any{orgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'file orders','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1,$2,$3,'test',1,'running')`, []any{taskID, mandateID, orgID}},
	} {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return orgID, mandateID, taskID
}

// pin publishes the graph as a recipe action and pins it on the mandate.
// facts, when set, validates it against real app manifests, as a publish
// does.
func pin(t *testing.T, s *storage.Store, orgID, mandateID, name string, kind recipe.Kind, g recipe.Graph, facts recipe.ConnectorFacts) storage.PublishedRevision {
	t.Helper()
	ctx := context.Background()
	if r := recipe.Validate(kind, g, recipe.Options{Facts: facts}); !r.OK() {
		t.Fatalf("test graph is invalid: %+v", r.Errors())
	}
	raw := mustMarshal(g)
	hash, err := recipe.Hash(g)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := s.PublishGraphRevision(ctx, storage.NewGraphRevision{
		OrgID: orgID, Mode: "test", Name: name, ExecutionMode: "available", Description: "Test recipe.",
		Risk: "custom", Effect: "write", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`), Authorize: []byte(`{}`),
		Verify: "read_after_write", Idempotency: "reconcilable", SchemaHash: hash, Kind: string(kind), Graph: raw, GraphHash: hash,
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `update mandates set capability_revision_ids = array_append(capability_revision_ids, $1) where id = $2`, pub.Revision.ID, mandateID); err != nil {
		t.Fatalf("pin: %v", err)
	}
	return pub
}

// harness drives one firing lease by lease, so a test controls exactly when
// a drive happens and can simulate a crash between two.
type harness struct {
	t        *testing.T
	store    *storage.Store
	driver   *Driver
	reg      *fakeRegistry
	auth     fakeAuthority
	orgID    string
	mandate  string
	task     string
	clock    time.Time
	token    int
	children ChildLauncher
	checker  ConnectionChecker
	// apps and conns, when set, replace the fake table connector with real
	// connectors and a resolver for them.
	apps  recipe.Registry
	conns ConnectionResolver
	// facts and rules, when set, describe writes for the workspace's rules
	// and have the guard apply them.
	facts recipe.ConnectorFacts
	rules operation.RuleChecker
}

func newHarness(t *testing.T, name string, g recipe.Graph) (*harness, string) {
	t.Helper()
	return newHarnessFor(t, name, g, nil)
}

// newHarnessFor is newHarness for a graph checked against real app
// manifests.
func newHarnessFor(t *testing.T, name string, g recipe.Graph, facts recipe.ConnectorFacts) (*harness, string) {
	t.Helper()
	s := testStore(t)
	orgID, mandateID, taskID := seedTask(t)
	pin(t, s, orgID, mandateID, name, recipe.KindAction, g, facts)
	h := &harness{t: t, store: s, reg: newFakeRegistry(), auth: fakeAuthority{capability: name},
		orgID: orgID, mandate: mandateID, task: taskID, clock: time.Now().UTC()}
	h.rebuild()
	return h, taskID
}

func (h *harness) rebuild() {
	var apps recipe.Registry = h.reg
	var conns ConnectionResolver = fakeConnections{}
	if h.apps != nil {
		apps, conns = h.apps, h.conns
	}
	d, err := NewDriver(Deps{
		Store: h.store, Connectors: apps, Facts: h.facts, Connections: conns, Checker: h.checker, Children: h.children,
		Clock: harnessClock{h: h}, Limits: Limits{MaxWrites: 5},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.driver = d
}

// place fires the recipe action the way the agent loop would: through the
// channel with the loop's execution key.
func (h *harness) place(name string, inputs map[string]any, wake int) string {
	h.t.Helper()
	res, err := NewChannel(h.store).Execute(context.Background(), shadway.Execution{
		Action: shadway.Action{Name: name, Params: inputs}, IdempotencyKey: fmt.Sprintf("exec:%s:%d:0", h.task, wake),
		// The loop forwards the mandate's spend ceiling; the firing's reservations
		// are checked against it, so a write with an amount needs one to run.
		Authority: shadway.Authority{MaxSpendMinor: harnessSpendCap},
	})
	if err != nil || !res.OK || res.Operation == nil {
		h.t.Fatalf("place = %+v, %v", res, err)
	}
	return res.Operation.ID
}

// drive leases just this operation as of the harness clock, exactly as the
// runner's sweep would (queued, or running with an expired lease), and runs
// one drive with ctx.
func (h *harness) drive(ctx context.Context, opID string) error {
	h.t.Helper()
	h.token++
	token := fmt.Sprintf("tok-%d", h.token)
	now := h.clock
	conn, err := pgx.Connect(context.Background(), os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		h.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	tag, err := conn.Exec(context.Background(), `update operations set lease_token = $1, lease_expires_at = $2
		where id = $3 and status in ('queued', 'running') and (lease_expires_at is null or lease_expires_at < $4)`,
		token, now.Add(time.Minute), opID, now)
	if err != nil {
		h.t.Fatalf("lease: %v", err)
	}
	if tag.RowsAffected() == 0 {
		return errNotLeased
	}
	op, err := h.store.GetOperation(context.Background(), opID)
	if err != nil {
		h.t.Fatal(err)
	}
	guard := operation.NewGuard(h.auth, realClock{})
	if h.rules != nil {
		guard = guard.WithRules(h.rules)
	}
	hd := operation.NewHandle(operation.HandleDeps{
		Store: h.store, Guard: h.auth, EffectGuard: guard, Clock: realClock{},
	}, token, op)
	return h.driver.Drive(ctx, hd)
}

var errNotLeased = fmt.Errorf("operation not leasable now")

// harnessSpendCap matches the fake authority's mandate limit.
const harnessSpendCap = 1_000_000

// advance moves the harness clock forward, past leases and deferrals.
func (h *harness) advance(d time.Duration) { h.clock = h.clock.Add(d) }

func (h *harness) op(id string) storage.Operation {
	h.t.Helper()
	op, err := h.store.GetOperation(context.Background(), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return op
}
