package execution_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// These integration tests drive the production executor's effect-intent machine
// against a real Postgres, standing in a fake channel for the provider. They
// prove the shadwayd half of the send path — admission, intent transitions,
// metering, and refusal replay — without a live Resend account; the provider
// channel's own idempotency and reconciliation are covered in providers/email.
// scriptedProxy is a fake channel whose external effect is idempotent under the
// operation id, exactly as a real provider channel is: the first Execute for an
// id runs the scripted outcome and counts a dispatch; a replay adopts the
// recorded outcome and dispatches nothing. This is what lets a test assert
// "exactly one external effect" across an admit and its replays.
type scriptedProxy struct {
	outcome    channel.ExecuteOutcome
	err        error
	seen       map[string]channel.ExecuteOutcome
	dispatches int
}

func newScriptedProxy(outcome channel.ExecuteOutcome) *scriptedProxy {
	return &scriptedProxy{outcome: outcome, seen: map[string]channel.ExecuteOutcome{}}
}

func (p *scriptedProxy) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	if p.err != nil {
		return channel.ExecuteOutcome{}, p.err
	}
	if rec, ok := p.seen[req.IdempotencyKey]; ok {
		return rec, nil
	}
	p.dispatches++
	p.seen[req.IdempotencyKey] = p.outcome
	return p.outcome, nil
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fixedClock pins the executor's clock so the quota window and usage timestamps
// are deterministic across a test's admit and replay.
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func execFixture(t *testing.T) (*storage.Store, *pgxpool.Pool, fixedClock) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	s, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(s.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return s, pool, fixedClock{t: time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)}
}

// seedRunnableMandate inserts the fixture chain LoadMandateForTask needs (org,
// actor, agent, revision, mandate, task) and returns the org and task ids; the
// first run's task id is the mandate id.
func seedRunnableMandate(t *testing.T, s *storage.Store, pool *pgxpool.Pool) (orgID, taskID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Exec Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	actorID := ids.New("act")
	agentID := ids.New("agt")
	agentRevID := ids.New("agr")
	mandateID := ids.New("mnd")
	if _, err := pool.Exec(ctx,
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`,
		actorID, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`,
		agentID, orgID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`,
		agentRevID, agentID); err != nil {
		t.Fatalf("seed agent revision: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		 values ($1,$2,'test',$3,$4,'do a thing','working',$5)`,
		mandateID, orgID, agentID, agentRevID, actorID); err != nil {
		t.Fatalf("seed mandate: %v", err)
	}
	// LoadMandateForTask joins the authority version; the executor reads its bytes
	// but never verifies them, so an empty document is enough to derive scope.
	if _, err := pool.Exec(ctx,
		`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		 values ($1,1,$2,'test','{}','{}',$3)`,
		mandateID, orgID, actorID); err != nil {
		t.Fatalf("seed authority version: %v", err)
	}
	if err := s.CreateTask(ctx, storage.TaskRow{
		TaskID: mandateID, MandateID: mandateID, OrgID: orgID, Mode: "test", Run: 1, RuntimeStatus: "running",
	}); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	return orgID, mandateID
}

func grantEmail(t *testing.T, s *storage.Store, orgID string, quota int64) {
	t.Helper()
	if _, err := s.GrantEntitlement(context.Background(), orgID, "test", "email", "beta-standard", &quota); err != nil {
		t.Fatalf("grant email: %v", err)
	}
}

// sendRequest builds the execute request the loop hands the executor for an
// email.send: the operation id names the task, and the credential ref is scoped
// to the derived tenant so validateRef accepts it.
func sendRequest(orgID, taskID, resourceID string, wake int) channel.ExecuteRequest {
	opID := "exec:" + taskID + ":" + strconv.Itoa(wake) + ":0"
	return channel.ExecuteRequest{
		Capability: "email",
		Action: shadway.Action{
			Name: "email.send", Effect: shadway.EffectWrite,
			Params: map[string]any{"to": "customer@example.com"},
		},
		Decision:       shadway.Decision{Verdict: shadway.Allow, Rule: "allow-email"},
		CredentialRef:  execution.BuildCredentialRef(orgID, "test", taskID, resourceID),
		IdempotencyKey: opID,
	}
}

func okOutcome() channel.ExecuteOutcome {
	return channel.ExecuteOutcome{Result: shadway.Result{OK: true, Proof: "email://message/re_test"}}
}

func newExecutor(t *testing.T, s *storage.Store, proxy execution.ChannelProxy, clk fixedClock) *execution.Executor {
	t.Helper()
	e, err := execution.New(execution.Deps{Proxy: proxy, Store: s, Clock: clk, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("build executor: %v", err)
	}
	return e
}

// newAdmissionExecutor builds an executor whose effect admission is governed by a
// static platform policy, so a test can drive the widened rate and capacity path.
func newAdmissionExecutor(t *testing.T, s *storage.Store, proxy execution.ChannelProxy, clk fixedClock, docs []admission.PolicyDocument) *execution.Executor {
	t.Helper()
	ctrl := admission.NewController(admission.NewStaticProvider(docs), s)
	e, err := execution.New(execution.Deps{
		Proxy: proxy, Store: s, Clock: clk, Logger: discardLogger(), Admission: ctrl,
	})
	if err != nil {
		t.Fatalf("build admission executor: %v", err)
	}
	return e
}

// TestExecuteDefersOverPlatformRate proves the wired executor honors a platform
// rate limit: the first send admits and dispatches, and a second over the spent
// window defers with a retry time, dispatching nothing and writing no intent, so
// the loop can wait it out and re-admit the same operation.
func TestExecuteDefersOverPlatformRate(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	// One email per hour, burst one, at the org scope for the email family.
	docs := []admission.PolicyDocument{{
		Layer: admission.LayerPlatform,
		Rules: []admission.PolicyRule{{
			ID: "org_email_rate", Plane: admission.PlaneEffect, Resource: "email", ScopeKind: admission.ScopeOrg,
			Rate: &admission.RateRule{
				Algorithm: admission.AlgorithmGCRA, Rate: admission.LimitOf(1),
				Period: time.Hour, Burst: admission.LimitOf(1),
			},
		}},
	}}
	proxy := newScriptedProxy(okOutcome())
	e := newAdmissionExecutor(t, s, proxy, clk, docs)

	first, err := e.Execute(ctx, sendRequest(orgID, taskID, ids.New("mr"), 0))
	if err != nil {
		t.Fatalf("first send: %v", err)
	}
	if !first.DeferUntil.IsZero() || !first.Result.OK {
		t.Fatalf("first send = %+v, want an admitted dispatch", first)
	}

	second := sendRequest(orgID, taskID, ids.New("mr"), 1)
	deferred, err := e.Execute(ctx, second)
	if err != nil {
		t.Fatalf("second send: %v", err)
	}
	if deferred.DeferUntil.IsZero() {
		t.Fatal("second send did not defer over the spent rate window")
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches = %d, want 1 (the deferred send must not dispatch)", proxy.dispatches)
	}
	if _, err := s.GetEffectIntent(ctx, second.IdempotencyKey); err != storage.ErrNotFound {
		t.Fatalf("deferred send wrote an intent (err=%v); a defer must write none", err)
	}
}

// TestExecuteReleasesRequestLeaseAfterTransport proves a request-class capacity
// lease is returned as soon as the provider call returns, not held through the
// settle bookkeeping: against a pool of one, two sequential sends both admit, which
// is only possible if the first released its slot after transport.
func TestExecuteReleasesRequestLeaseAfterTransport(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	// A concurrency pool of one at the org scope for the email family.
	docs := []admission.PolicyDocument{{
		Layer: admission.LayerPlatform,
		Rules: []admission.PolicyRule{{
			ID: "org_email_concurrency", Plane: admission.PlaneEffect, Resource: "email", ScopeKind: admission.ScopeOrg,
			Capacity: &admission.CapacityRule{Max: admission.LimitOf(1)},
		}},
	}}
	e := newAdmissionExecutor(t, s, newScriptedProxy(okOutcome()), clk, docs)

	for i := 0; i < 3; i++ {
		out, err := e.Execute(ctx, sendRequest(orgID, taskID, ids.New("mr"), i))
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		if !out.DeferUntil.IsZero() || !out.Result.OK {
			t.Fatalf("send %d = %+v, want an admitted dispatch; the prior slot was not released", i, out)
		}
	}
}

// TestExecuteFreshSendMetersOnce walks the happy path: a fresh admission
// dispatches once, records exactly one usage unit, and resolves the intent — and
// a replay of the same operation adopts the recorded effect without dispatching
// or metering again.
func TestExecuteFreshSendMetersOnce(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	proxy := newScriptedProxy(okOutcome())
	e := newExecutor(t, s, proxy, clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)

	outcome, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !outcome.Result.OK || outcome.Result.Proof == "" {
		t.Fatalf("outcome = %+v, want OK with proof", outcome.Result)
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches = %d, want 1", proxy.dispatches)
	}
	if intent, err := s.GetEffectIntent(ctx, req.IdempotencyKey); err != nil || intent.State != storage.IntentResolved {
		t.Fatalf("intent = %+v err %v, want resolved", intent, err)
	}
	if sum, err := s.SumUsageByMandate(ctx, taskID); err != nil || sum != 1 {
		t.Fatalf("usage sum = %d err %v, want 1", sum, err)
	}

	// Replay: the resolved intent adopts the effect, metering nothing new.
	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches after replay = %d, want 1", proxy.dispatches)
	}
	if sum, _ := s.SumUsageByMandate(ctx, taskID); sum != 1 {
		t.Fatalf("usage after replay = %d, want 1", sum)
	}
}

// mandateEventTypes returns the event types on a mandate's stream, in order —
// the public projection the executor's lifecycle emits.
func mandateEventTypes(t *testing.T, s *storage.Store, orgID, mandateID string) []string {
	t.Helper()
	events, err := s.ListMandateEventsAsc(context.Background(), orgID, "test", mandateID, 0, 100)
	if err != nil {
		t.Fatalf("list mandate events: %v", err)
	}
	types := make([]string, len(events))
	for i, ev := range events {
		types[i] = ev.Type
	}
	return types
}

// TestExecuteEmitsLifecycleEvents proves the execution stream: a successful send
// emits started then completed, exactly once each, and a replay adds neither.
func TestExecuteEmitsLifecycleEvents(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	e := newExecutor(t, s, newScriptedProxy(okOutcome()), clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)
	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := []string{"capability.execution_started", "capability.execution_completed"}
	if got := mandateEventTypes(t, s, orgID, taskID); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}

	// Replay adopts the recorded effect and re-announces nothing.
	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if got := mandateEventTypes(t, s, orgID, taskID); !slices.Equal(got, want) {
		t.Fatalf("events after replay = %v, want %v", got, want)
	}
}

// TestExecuteEmitsFailedOnDenial proves a refused effect announces a single
// failed event and never a started one — it never ran.
func TestExecuteEmitsFailedOnDenial(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)

	e := newExecutor(t, s, newScriptedProxy(okOutcome()), clk)
	if _, err := e.Execute(ctx, sendRequest(orgID, taskID, ids.New("mr"), 0)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := []string{"capability.execution_failed"}
	if got := mandateEventTypes(t, s, orgID, taskID); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// TestExecuteEmitsFailedOnRejection proves a definitive provider rejection closes
// the lifecycle with started then failed.
func TestExecuteEmitsFailedOnRejection(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	proxy := newScriptedProxy(channel.ExecuteOutcome{Result: shadway.Result{OK: false, Err: "send_rejected"}})
	e := newExecutor(t, s, proxy, clk)
	if _, err := e.Execute(ctx, sendRequest(orgID, taskID, ids.New("mr"), 0)); err != nil {
		t.Fatalf("execute: %v", err)
	}
	want := []string{"capability.execution_started", "capability.execution_failed"}
	if got := mandateEventTypes(t, s, orgID, taskID); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// TestExecuteAbandonsWithoutEntitlement proves a send with no email add-on never
// reaches the channel: it records an abandoned intent carrying the denial code
// and replays that refusal deterministically.
func TestExecuteAbandonsWithoutEntitlement(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)

	proxy := newScriptedProxy(okOutcome())
	e := newExecutor(t, s, proxy, clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)

	outcome, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if outcome.Result.OK || outcome.Result.Err != entitlements.CodeNotEnabled {
		t.Fatalf("outcome = %+v, want failure %q", outcome.Result, entitlements.CodeNotEnabled)
	}
	if proxy.dispatches != 0 {
		t.Fatalf("dispatches = %d, want 0", proxy.dispatches)
	}
	intent, err := s.GetEffectIntent(ctx, req.IdempotencyKey)
	if err != nil || intent.State != storage.IntentAbandoned || intent.ErrorCode != entitlements.CodeNotEnabled {
		t.Fatalf("intent = %+v err %v, want abandoned/%s", intent, err, entitlements.CodeNotEnabled)
	}

	// Replay the refusal: still no dispatch, same recorded code.
	outcome, err = e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if outcome.Result.Err != entitlements.CodeNotEnabled || proxy.dispatches != 0 {
		t.Fatalf("replay outcome = %+v dispatches = %d", outcome.Result, proxy.dispatches)
	}
}

// TestExecuteRefusesWithoutResource proves the resource gate: an entitled send
// with no managed resource in its credential ref is refused before the
// entitlement even matters, so a send can never run without a sender to send as.
func TestExecuteRefusesWithoutResource(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	proxy := newScriptedProxy(okOutcome())
	e := newExecutor(t, s, proxy, clk)
	// An empty credential ref stands for a task with no pinned sender.
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)
	req.CredentialRef = ""

	outcome, err := e.Execute(ctx, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if outcome.Result.Err != entitlements.CodeUnavailable || proxy.dispatches != 0 {
		t.Fatalf("outcome = %+v dispatches = %d, want %s / 0", outcome.Result, proxy.dispatches, entitlements.CodeUnavailable)
	}
}

// TestExecuteRejectsForeignCredentialRef proves a ref scoped to another tenant is
// a wiring bug, not authority: the executor derives scope from the operation id
// and fails hard rather than executing.
func TestExecuteRejectsForeignCredentialRef(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	proxy := newScriptedProxy(okOutcome())
	e := newExecutor(t, s, proxy, clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)
	// Re-scope the ref to a foreign org — the same shape, a different tenant.
	req.CredentialRef = execution.BuildCredentialRef(ids.New("org"), "test", taskID, ids.New("mr"))

	if _, err := e.Execute(ctx, req); err == nil {
		t.Fatal("expected a wiring error for a foreign credential ref")
	}
	if proxy.dispatches != 0 {
		t.Fatalf("dispatches = %d, want 0", proxy.dispatches)
	}
}

// TestExecuteResolvesDefinitiveRejection proves a definitive provider failure is
// terminal: the intent resolves with the failure code rather than lingering as
// executed, and a rejected effect is not billed.
func TestExecuteResolvesDefinitiveRejection(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	proxy := newScriptedProxy(channel.ExecuteOutcome{Result: shadway.Result{OK: false, Err: "send_rejected"}})
	e := newExecutor(t, s, proxy, clk)
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)

	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("execute: %v", err)
	}
	intent, err := s.GetEffectIntent(ctx, req.IdempotencyKey)
	if err != nil || intent.State != storage.IntentResolved || intent.ErrorCode != "send_rejected" {
		t.Fatalf("intent = %+v err %v, want resolved/send_rejected", intent, err)
	}
	if sum, _ := s.SumUsageByMandate(ctx, taskID); sum != 0 {
		t.Fatalf("usage = %d, want 0 for a rejected send", sum)
	}
}

// TestExecuteResumesExecutedIntent is the crash-hole finalization: an intent
// stranded in executed (the effect landed, the settlement crashed) is finalized
// by a retry — usage recorded, intent resolved — without a second admission. A
// fresh send afterward, once the entitlement is suspended, is denied: recovery
// finishes the authorized effect but never authorizes a new one.
func TestExecuteResumesExecutedIntent(t *testing.T) {
	s, pool, clk := execFixture(t)
	ctx := context.Background()
	orgID, taskID := seedRunnableMandate(t, s, pool)
	grantEmail(t, s, orgID, 10)

	// Simulate the crash state: an admitted, dispatched, but unsettled intent.
	req := sendRequest(orgID, taskID, ids.New("mr"), 0)
	if _, err := s.AdmitEffectIntent(ctx, storage.AdmitRequest{
		OperationID: req.IdempotencyKey, OrgID: orgID, Mode: "test", TaskID: taskID,
		Capability: "email.send", Action: "email.send", Addon: "email",
		WindowStart: entitlements.QuotaWindowStart(clk.Now()),
	}, func(storage.EntitlementSnapshot) storage.AdmitDecision {
		return storage.AdmitDecision{Admit: true}
	}, nil); err != nil {
		t.Fatalf("seed intent: %v", err)
	}
	if _, err := s.MarkEffectIntentExecuted(ctx, req.IdempotencyKey); err != nil {
		t.Fatalf("mark executed: %v", err)
	}

	proxy := newScriptedProxy(okOutcome())
	e := newExecutor(t, s, proxy, clk)
	if _, err := e.Execute(ctx, req); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if intent, err := s.GetEffectIntent(ctx, req.IdempotencyKey); err != nil || intent.State != storage.IntentResolved {
		t.Fatalf("intent = %+v err %v, want resolved", intent, err)
	}
	if sum, _ := s.SumUsageByMandate(ctx, taskID); sum != 1 {
		t.Fatalf("usage = %d, want 1", sum)
	}

	// The entitlement is now suspended. A fresh, unadmitted send is refused —
	// recovery of the old effect did not open the door to a new one.
	if _, err := s.SetEntitlementStatus(ctx, orgID, "test", "email", storage.EntitlementSuspended); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	fresh := sendRequest(orgID, taskID, ids.New("mr"), 1)
	outcome, err := e.Execute(ctx, fresh)
	if err != nil {
		t.Fatalf("fresh send: %v", err)
	}
	if outcome.Result.OK || outcome.Result.Err != entitlements.CodeUnavailable {
		t.Fatalf("fresh outcome = %+v, want %s", outcome.Result, entitlements.CodeUnavailable)
	}
	if proxy.dispatches != 1 {
		t.Fatalf("dispatches = %d, want 1 (only the resumed effect)", proxy.dispatches)
	}
}
