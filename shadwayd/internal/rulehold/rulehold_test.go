package rulehold

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// recordingExecutor stands in for the channels: it records what it sent.
type recordingExecutor struct {
	mu   sync.Mutex
	sent []channel.ExecuteRequest
}

func (e *recordingExecutor) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, req)
	return channel.ExecuteOutcome{Result: shadway.Result{OK: true, Output: map[string]any{"message_id": "msg_1"}}}, nil
}

func (e *recordingExecutor) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.sent)
}

// allowEmail authorizes email.send and phone.call, so only the workspace's
// rules decide.
type allowEmail struct{}

func (allowEmail) Authorize(context.Context, string) (shadway.Mandate, gateway.State, error) {
	return shadway.Mandate{
		Version: 1, ExpiresAt: time.Now().Add(24 * time.Hour),
		Allow:  []shadway.Rule{{ID: "a", Action: "email.send"}, {ID: "b", Action: "phone.call"}},
		Limits: shadway.Limits{MaxSpendMinor: 1000, MaxActions: 20}, OnBoundary: shadway.BoundaryPause,
	}, gateway.State{}, nil
}

func testStore(t *testing.T) *storage.Store {
	t.Helper()
	url := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	s, err := storage.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func seedTask(t *testing.T) (orgID, taskID string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	orgID, mandateID := ids.New("org"), ids.New("mnd")
	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,'Test Org','2026-08-12','{}')`, []any{orgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'interviews','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1,$1,$2,'test',1,'running')`, []any{mandateID, orgID}},
	} {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return orgID, mandateID
}

// drive leases the operation and runs one drive, as the runner would.
func drive(t *testing.T, store *storage.Store, d *Driver, opID string, n int) storage.Operation {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("SHADWAYD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	token := fmt.Sprintf("tok-%d", n)
	if _, err := conn.Exec(ctx, `update operations set lease_token = $1, lease_expires_at = now() + interval '1 minute' where id = $2`, token, opID); err != nil {
		t.Fatal(err)
	}
	op, err := store.GetOperation(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	guard := operation.NewGuard(allowEmail{}, systemClock{}).WithRules(rulecheck.New(store))
	h := operation.NewHandle(operation.HandleDeps{Store: store, EffectGuard: guard, Clock: systemClock{}}, token, op)
	if err := d.Drive(ctx, h); err != nil {
		t.Fatal(err)
	}
	op, err = store.GetOperation(ctx, opID)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func sendRequest(taskID string, idx int, to string) channel.ExecuteRequest {
	return channel.ExecuteRequest{
		Capability: "email",
		Action: shadway.Action{
			Name: "email.send", Params: map[string]any{"to": to, "subject": "Final interview", "body": "Could you do Thursday?"},
			Effect: shadway.EffectWrite, Audience: []string{to},
		},
		Decision:       shadway.Decision{Verdict: shadway.Allow},
		IdempotencyKey: fmt.Sprintf("exec:%s:%d:0", taskID, idx),
	}
}

// TestAnAskedMessageWaitsBesideTheJob sends a first email to someone outside
// the workspace. The starter rule asks first: the email becomes an operation
// the job works beside, nothing is sent until someone approves, and then it is
// sent once under the loop's key. The person is a known contact afterwards, so
// the next email to them goes straight out.
func TestAnAskedMessageWaitsBesideTheJob(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	orgID, taskID := seedTask(t)
	inner := &recordingExecutor{}
	holding := New(inner, store, rulecheck.New(store), systemClock{})
	driver := NewDriver(store, inner)

	req := sendRequest(taskID, 0, "priya@lumen.com")
	out, err := holding.Execute(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Result.OK || out.Result.Operation == nil || out.Result.Operation.Kind != Kind {
		t.Fatalf("result = %+v, want a held operation", out.Result)
	}
	again, err := holding.Execute(ctx, req)
	if err != nil || again.Result.Operation == nil || again.Result.Operation.ID != out.Result.Operation.ID {
		t.Fatalf("a replayed placement = %+v, %v; want the same operation", again.Result, err)
	}
	if inner.count() != 0 {
		t.Fatal("the email went out before anyone answered")
	}

	opID := out.Result.Operation.ID
	op := drive(t, store, driver, opID, 1)
	if op.Status != storage.OpWaitingApproval {
		t.Fatalf("status = %s (%s)", op.Status, op.ProgressSummary)
	}
	needs, err := store.ListPendingOperationNeeds(ctx, opID)
	if err != nil || len(needs) != 1 {
		t.Fatalf("needs = %+v, %v", needs, err)
	}
	if _, _, err := store.AnswerOperationNeed(ctx, opID, storage.OpFence{Version: &op.StateVersion}, storage.AnswerNeed{
		NeedID: needs[0].ID, Approve: true, At: time.Now(), DecidedBy: "act_alex",
	}); err != nil {
		t.Fatal(err)
	}

	op = drive(t, store, driver, opID, 2)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s)", op.Status, op.ProgressSummary)
	}
	if inner.count() != 1 || inner.sent[0].IdempotencyKey != req.IdempotencyKey {
		t.Fatalf("sent = %+v, want the email once under the loop's key", inner.sent)
	}

	firstContact := rules.Starter(orgID, "test")[0].ID
	recent, err := store.RecentRuleDecisions(ctx, orgID, "test", firstContact, 5)
	if err != nil || len(recent) != 1 || recent[0].Resolution != storage.RuleApproved {
		t.Fatalf("decisions = %+v, %v", recent, err)
	}

	next, err := holding.Execute(ctx, sendRequest(taskID, 1, "Priya@Lumen.com"))
	if err != nil || next.Result.Operation != nil || inner.count() != 2 {
		t.Fatalf("a second email to a known contact = %+v, %v; sent %d", next.Result, err, inner.count())
	}
}

// TestANeverRuleRefusesAMessage refuses an email a never rule covers, and
// records the refusal.
func TestANeverRuleRefusesAMessage(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	orgID, taskID := seedTask(t)
	list, err := store.AddCompanyList(ctx, orgID, "test", "usr_a", "Competitors", []string{"rival.com"})
	if err != nil {
		t.Fatal(err)
	}
	never := rules.Rule{
		ID: ids.New("rul"), Outcome: rules.Never, Activities: []rules.Activity{rules.Message}, Instead: rules.InsteadSkip,
		Conditions: rules.Conditions{Reaching: &rules.Reaching{Lists: []string{list.ID}}},
	}
	if _, err := store.AddWorkspaceRule(ctx, orgID, "test", "usr_a", never, rules.Starter(orgID, "test")); err != nil {
		t.Fatal(err)
	}
	inner := &recordingExecutor{}
	out, err := New(inner, store, rulecheck.New(store), systemClock{}).Execute(ctx, sendRequest(taskID, 0, "sam@rival.com"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.OK || out.Result.Err != ErrCodeRuleRefused || inner.count() != 0 {
		t.Fatalf("result = %+v, sent %d", out.Result, inner.count())
	}
	counts, err := store.RuleDecisionCounts(ctx, orgID, "test", time.Now().Add(-time.Hour))
	if err != nil || counts[never.ID][storage.RuleRefused] != 1 {
		t.Fatalf("counts = %+v, %v", counts, err)
	}
}

func TestWaitingTextSaysWhenACallGoesAhead(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	until := time.Date(2026, 10, 9, 8, 0, 0, 0, chicago)
	call := shadway.Action{Name: rulecheck.CallAction, Audience: []string{"+13125550147"}}
	if got, want := waitingText(call, until), "Calling (312) 555-0147 at 8:00 AM CDT, when the workspace's calling hours allow it."; got != want {
		t.Errorf("waitingText(call) = %q, want %q", got, want)
	}
	email := shadway.Action{Name: "email.send", Audience: []string{"priya@lumen.com"}}
	if got, want := waitingText(email, until), "Waiting until 8:00 AM CDT, when the workspace's rules allow it."; got != want {
		t.Errorf("waitingText(email) = %q, want %q", got, want)
	}
}
