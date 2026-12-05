package service_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// fakeStarter records the task ids it was asked to start, standing in for the DBOS
// runtime the composition root supplies.
type fakeStarter struct {
	started []string
	err     error
}

func (f *fakeStarter) Start(_ context.Context, taskID string) error {
	f.started = append(f.started, taskID)
	return f.err
}

// fakeModels answers a fixed verdict for the model check.
type fakeModels struct{ ok bool }

func (f fakeModels) Supports(string) bool { return f.ok }

// mandateFixture seeds one org, actor, agent (granting one capability), and the
// registered capability, and returns the service under test plus the ids a create
// call needs. The starter is returned so a test can assert the run was started.
func mandateFixture(t *testing.T, models service.ModelChecker) (*service.Mandates, *fakeStarter, *signer.Ed25519Signer, *storage.Store, string, string, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()

	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open seed pool: %v", err)
	}
	t.Cleanup(pool.Close)

	key, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatal(err)
	}

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	actorID := ids.New("act")
	if _, err := pool.Exec(ctx,
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`,
		actorID, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}

	// A registered capability the agent may grant. Seeded raw because the create
	// path only reads the catalog; its write path is the capability service's.
	capID := ids.New("cap")
	if _, err := pool.Exec(ctx,
		`insert into capabilities (id, org_id, mode, name, execution_mode) values ($1,$2,'test','email.send','available')`,
		capID, orgID); err != nil {
		t.Fatalf("seed capability: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`insert into capability_revisions (id, capability_id, revision, description, risk, effect,
		   input_schema, output_schema, authorize, verify, idempotency, schema_hash)
		 values ($1,$2,1,'Send an email','communications','write','{}','{}','{}','none','keyed',$3)`,
		ids.New("cpr"), capID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("seed capability revision: %v", err)
	}

	agent, err := store.CreateAgent(ctx, storage.NewAgent{
		OrgID: orgID, Mode: "test", Name: "Collector", Model: "anthropic/claude-x",
		Capabilities: []string{"email.send"}, Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	starter := &fakeStarter{}
	clock := fixedClock{t: time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)}
	svc := service.NewMandates(store, sig, models, starter, clock, sourcecatalog.New(store, clock, sourcecatalog.Options{}), nil)
	return svc, starter, sig, store, orgID, actorID, agent.ID
}

func TestCreateMandateSignsPinsAndStarts(t *testing.T) {
	svc, starter, sig, _, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()

	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID:   agentID,
		Objective: "collect the outstanding invoice",
	})
	if err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}

	if mandate.Status != string(gen.MandateStatusCreated) {
		t.Errorf("status = %q, want created", mandate.Status)
	}
	if len(mandate.CapabilityRevisionIDs) != 1 {
		t.Errorf("pinned capability revisions = %v, want one", mandate.CapabilityRevisionIDs)
	}
	if len(starter.started) != 1 || starter.started[0] != mandate.ID {
		t.Errorf("started = %v, want [%s]", starter.started, mandate.ID)
	}

	// The stored authority verifies under the signing key and scopes the granted
	// capability's namespace.
	loaded, err := storageLoad(t, ctx, sig, orgID, mandate.ID)
	if err != nil {
		t.Fatalf("load signed mandate: %v", err)
	}
	if len(loaded.Capabilities) != 1 || loaded.Capabilities[0] != "email" {
		t.Errorf("scoped capabilities = %v, want [email]", loaded.Capabilities)
	}
	if len(loaded.Allow) != 1 || loaded.Allow[0].Action != "email.send" {
		t.Errorf("allow rules = %+v, want one email.send rule", loaded.Allow)
	}
}

func TestCreateMandateStartFailureStillReturnsCommittedMandate(t *testing.T) {
	svc, starter, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	starter.err = errors.New("scheduler outcome unknown")

	mandate, err := svc.CreateMandate(context.Background(), orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "perform exactly once",
	})
	if err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	if len(starter.started) != 1 || starter.started[0] != mandate.ID {
		t.Fatalf("started = %v, want committed task %s", starter.started, mandate.ID)
	}
	stored, err := store.GetMandate(context.Background(), mandate.ID, orgID, "test")
	if err != nil {
		t.Fatalf("GetMandate: %v", err)
	}
	if stored.ID != mandate.ID || stored.Status != string(gen.MandateStatusCreated) {
		t.Fatalf("stored = %+v, returned = %+v", stored, mandate)
	}
}

func TestCreateMandateRejectsUnsupportedModel(t *testing.T) {
	svc, _, _, _, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: false})
	_, err := svc.CreateMandate(context.Background(), orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "x",
	})
	if err == nil || !isErr(err, service.ErrModelUnsupported) {
		t.Fatalf("err = %v, want ErrModelUnsupported", err)
	}
}

func TestCreateMandateRejectsUngrantedCapability(t *testing.T) {
	svc, _, _, _, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	// The agent grants email.send only; authority asking for phone.call must fail.
	_, err := svc.CreateMandate(context.Background(), orgID, "test", actorID, service.NewMandate{
		AgentID:   agentID,
		Objective: "x",
		Authority: gen.Authority{Capabilities: &[]string{"phone.call"}},
	})
	var notGranted *service.CapabilityNotGrantedError
	if err == nil || !asErr(err, &notGranted) {
		t.Fatalf("err = %v, want CapabilityNotGrantedError", err)
	}
}

func TestCreateMandateUnknownAgent(t *testing.T) {
	svc, _, _, _, orgID, actorID, _ := mandateFixture(t, fakeModels{ok: true})
	_, err := svc.CreateMandate(context.Background(), orgID, "test", actorID, service.NewMandate{
		AgentID: ids.New("agt"), Objective: "x",
	})
	if err == nil || !isErr(err, service.ErrAgentNotFound) {
		t.Fatalf("err = %v, want ErrAgentNotFound", err)
	}
}

func TestMandateLifecyclePreservesStateAndRecoversResumeStart(t *testing.T) {
	svc, starter, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "finish the work",
	})
	if err != nil {
		t.Fatalf("create mandate: %v", err)
	}
	if err := store.UpdateMandateStatus(ctx, mandate.ID, storage.StatusUpdate{Status: "working"}); err != nil {
		t.Fatal(err)
	}

	paused, err := svc.PauseMandate(ctx, orgID, "test", mandate.ID, "operator review")
	if err != nil {
		t.Fatalf("pause mandate: %v", err)
	}
	if paused.Status != "working" || paused.CurrentSummary != "Pause requested: operator review" {
		t.Errorf("pause response = %+v", paused)
	}
	control, err := store.GetTaskControl(ctx, mandate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !control.PauseRequested {
		t.Errorf("control after pause = %+v", control)
	}
	if err := store.UpdateMandateStatus(ctx, mandate.ID, storage.StatusUpdate{Status: "paused"}); err != nil {
		t.Fatal(err)
	}
	checkpoint := agent.State{Spent: 42, ActionCount: 3, Outcome: "keep this context"}
	if err := store.SaveState(ctx, mandate.ID, checkpoint); err != nil {
		t.Fatal(err)
	}

	startErr := errors.New("scheduler result unknown")
	starter.err = startErr
	if _, err := svc.ResumeMandate(ctx, orgID, "test", mandate.ID, "continue"); !errors.Is(err, startErr) {
		t.Fatalf("first resume error = %v, want scheduler error", err)
	}
	if len(starter.started) != 2 || starter.started[1] != mandate.ID+"/r2" {
		t.Fatalf("starts after failed resume = %v", starter.started)
	}

	starter.err = nil
	resumed, err := svc.ResumeMandate(ctx, orgID, "test", mandate.ID, "continue")
	if err != nil {
		t.Fatalf("retry resume: %v", err)
	}
	if resumed.Status != "created" {
		t.Errorf("resumed status = %q, want created", resumed.Status)
	}
	if len(starter.started) != 3 || starter.started[2] != mandate.ID+"/r2" {
		t.Fatalf("resume retry did not reuse prepared task: %v", starter.started)
	}
	latest, err := store.LatestMandateRun(ctx, mandate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if latest.Run != 2 || latest.TaskID != mandate.ID+"/r2" {
		t.Errorf("latest run = %+v, want r2", latest)
	}
	state, err := store.LoadState(ctx, latest.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Spent != checkpoint.Spent || state.ActionCount != checkpoint.ActionCount || state.Outcome != checkpoint.Outcome {
		t.Errorf("resumed state = %+v, want %+v", state, checkpoint)
	}

	canceled, err := svc.CancelMandate(ctx, orgID, "test", mandate.ID, "no longer needed")
	if err != nil {
		t.Fatalf("cancel mandate: %v", err)
	}
	if canceled.Status != "canceled" || canceled.CurrentSummary != "Canceled: no longer needed" {
		t.Errorf("cancel response = %+v", canceled)
	}
	if _, err := svc.CancelMandate(ctx, orgID, "test", mandate.ID, "again"); err == nil {
		t.Fatal("canceling a terminal mandate succeeded")
	} else {
		var stateErr *ontology.Error
		if !errors.As(err, &stateErr) || stateErr.Code != ontology.CodeInvalidState {
			t.Fatalf("second cancel error = %v, want invalid-state ontology error", err)
		}
	}
}

// storageLoad reads a mandate's signed authority back through the runtime's load
// path and re-verifies it, proving the create path signed a genuine document.
func storageLoad(t *testing.T, ctx context.Context, sig shadway.Signer, orgID, mandateID string) (shadway.Mandate, error) {
	t.Helper()
	store, err := storage.New(ctx, os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		return shadway.Mandate{}, err
	}
	t.Cleanup(store.Close)
	tm, err := store.LoadMandateForTask(ctx, mandateID) // run 1: task id == mandate id
	if err != nil {
		return shadway.Mandate{}, err
	}
	var m shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &m); err != nil {
		return shadway.Mandate{}, err
	}
	if err := m.Verify(sig); err != nil {
		return shadway.Mandate{}, err
	}
	return m, nil
}

func isErr(err, target error) bool { return errors.Is(err, target) }

func asErr[T error](err error, target *T) bool { return errors.As(err, target) }

func TestSandboxLifetimeIsSignedIntoAuthority(t *testing.T) {
	_, starter, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := fixedClock{t: now}
	svc := service.NewMandates(store, sig, fakeModels{ok: true}, starter, clock, sourcecatalog.New(store, clock, sourcecatalog.Options{}), nil)
	if err := store.PublishStandardPlan(ctx, orgID, ids.New("plan"), billingplan.Sandbox, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	requested := now.Add(7 * 24 * time.Hour)
	created, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "send a reminder", ExpiresAt: &requested})
	if err != nil {
		t.Fatal(err)
	}
	want := now.Add(48 * time.Hour)
	if created.ExpiresAt == nil || !created.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", created.ExpiresAt, want)
	}
	signed, err := storageLoad(t, ctx, sig, orgID, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !signed.ExpiresAt.Equal(want) {
		t.Fatalf("signed expiry = %v, want %v", signed.ExpiresAt, want)
	}
}

// Approval routing is signed authority: it survives the round trip through
// storage and verifies, and a mandate that names no routes signs none.
func TestApprovalRoutingIsSignedIntoTheMandate(t *testing.T) {
	mandates, _, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandates.UseApprovalDefaults(service.NewApprovalRouting(store))
	timeout, skip := "2h", gen.ApprovalRouteRuleOnTimeout("skip")
	routes := []gen.ApprovalRouteRule{{Assignee: gen.ApprovalAssignee{Kind: "person", Id: "user_ops"}, Timeout: &timeout, OnTimeout: &skip}}
	routed, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "routed", Authority: gen.Authority{Approval: &gen.ApprovalAuthority{Routes: &routes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := storageLoad(t, ctx, sig, orgID, routed.ID)
	if err != nil {
		t.Fatal(err)
	}
	route, ok := m.Approvals.RouteFor(shadway.ConsequenceHigh)
	if !ok || route.Assignee.Ref != "user_ops" || route.Timeout != 2*time.Hour || route.OnTimeout != shadway.OnTimeoutSkip {
		t.Fatalf("signed routing = %+v", m.Approvals)
	}

	plain, err := mandates.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{AgentID: agentID, Objective: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	if m, err := storageLoad(t, ctx, sig, orgID, plain.ID); err != nil || len(m.Approvals.Routes) != 0 {
		t.Fatalf("unrouted mandate = %+v, %v", m.Approvals, err)
	}
}
