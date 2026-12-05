package runtimeadapt_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fixedClock is a deterministic clock so status events carry a known occurrence
// time rather than an ambient reading.
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// harness opens a store and a raw pool (for seeding rows storage has no public
// creator for), and seeds one signed mandate ready to run. It returns the store,
// signer, and the mandate id, which is also the first run's task id.
func harness(t *testing.T) (*storage.Store, *signer.Ed25519Signer, string) {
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
	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	for _, ex := range []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Collector','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Collector','anthropic/claude-x')`, []any{agentRevID, agentID}},
	} {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	mandateID := ids.New("mnd")
	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID,
		Principal: orgID, Subject: "debtor@example.com",
		Capabilities: []string{"email"},
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	doc, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateMandate(ctx, storage.NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "collect the outstanding invoice", CreatedBy: actorID,
		Authority: []byte(`{"capabilities":["email"]}`), SignedDocument: doc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
			Data:       json.RawMessage(`{"mandate":{"id":"` + mandateID + `"}}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "mandate.created:" + mandateID,
		},
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	return store, sig, mandateID
}

func TestStoreLoadTaskVerifiesAndReconstructsGrants(t *testing.T) {
	store, sig, taskID := harness(t)
	st := runtimeadapt.NewStore(store, sig)

	task, err := st.LoadTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	if task.Family != "Collector" || task.Goal != "collect the outstanding invoice" {
		t.Errorf("task identity = %+v", task)
	}
	if len(task.Grants) != 1 || task.Grants[0].Capability != "email" {
		t.Errorf("grants = %+v, want one email grant mirroring the mandate", task.Grants)
	}
	// With no active email_sender resource provisioned for this tenant, the grant
	// has no resource to pin, so it carries no credential handle.
	if task.Grants[0].CredentialRef != "" {
		t.Errorf("grant credential ref = %q, want empty with no active resource", task.Grants[0].CredentialRef)
	}
}

// TestStoreLoadTaskRejectsForeignSignature proves LoadTask re-verifies rather than
// trusting the stored bytes: a signer whose keyring does not hold the signing key
// must refuse to load the task.
func TestStoreLoadTaskRejectsForeignSignature(t *testing.T) {
	store, _, taskID := harness(t)

	other, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := signer.New("k2", map[string]ed25519.PrivateKey{"k2": other})
	if err != nil {
		t.Fatal(err)
	}
	st := runtimeadapt.NewStore(store, foreign)

	if _, err := st.LoadTask(context.Background(), taskID); err == nil {
		t.Fatal("LoadTask accepted a mandate the verifier could not verify")
	}
}

func TestControllerReadsPauseAndCancel(t *testing.T) {
	store, _, taskID := harness(t)
	ctx := context.Background()
	ctrl := runtimeadapt.NewController(store)

	c, err := ctrl.Check(ctx, taskID)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if c.PauseRequested || c.Canceled {
		t.Errorf("fresh mandate control = %+v, want zero", c)
	}

	// A canceled mandate reports Canceled; the command path moves the status.
	if err := store.UpdateMandateStatus(ctx, taskID, storage.StatusUpdate{Status: "canceled"}); err != nil {
		t.Fatal(err)
	}
	c, err = ctrl.Check(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Canceled {
		t.Errorf("canceled mandate control = %+v, want Canceled", c)
	}
}

func TestApprovalNotifierPersistsExactActionOnce(t *testing.T) {
	store, _, taskID := harness(t)
	ctx := context.Background()
	orgID := mandateOrg(t, store, taskID)
	requestedAt := time.Date(2026, 8, 18, 15, 0, 0, 0, time.UTC)
	notification := shadway.Notification{
		IdempotencyKey: "approval:" + taskID + ":0:0",
		Body:           "Approve sending this exact quote?",
		Meta: map[string]string{
			"task_id": taskID, "workflow_id": taskID, "resume_topic": "approval:" + taskID + ":0:0",
			"action":        `{"capability":"email.send","arguments":{"amount":22500,"to":"buyer@example.com"},"consequence":"Above autonomous threshold."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  requestedAt.Format(time.RFC3339Nano),
			"expires_at":    requestedAt.Add(time.Hour).Format(time.RFC3339Nano),
		},
	}
	notifier := runtimeadapt.NewApprovalNotifier(store)
	if err := notifier.Notify(ctx, notification); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if err := notifier.Notify(ctx, notification); err != nil {
		t.Fatalf("Notify replay: %v", err)
	}

	approvals, err := store.ListApprovals(ctx, orgID, "test", storage.ApprovalFilter{}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(approvals) != 1 {
		t.Fatalf("approvals = %d, want 1", len(approvals))
	}
	var action struct {
		Capability string         `json:"capability"`
		Arguments  map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(approvals[0].Action, &action); err != nil {
		t.Fatal(err)
	}
	if action.Capability != "email.send" || action.Arguments["to"] != "buyer@example.com" {
		t.Fatalf("stored action = %+v", action)
	}
	head, err := store.GetMandate(ctx, taskID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "needs_approval" || head.CurrentApprovalID == nil ||
		*head.CurrentApprovalID != approvals[0].ID {
		t.Fatalf("mandate projection = %+v", head)
	}
	if err := notifier.ExpireApproval(
		ctx,
		notification.IdempotencyKey,
		requestedAt.Add(time.Hour),
	); err != nil {
		t.Fatalf("ExpireApproval: %v", err)
	}
	expired, err := store.GetApproval(ctx, approvals[0].ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if expired.Status != "expired" || len(expired.Decision) != 0 {
		t.Fatalf("expired approval = %+v", expired)
	}
}

func TestApprovalNotifierRejectsRoutingSubstitution(t *testing.T) {
	store, _, taskID := harness(t)
	requestedAt := time.Date(2026, 8, 18, 15, 0, 0, 0, time.UTC)
	err := runtimeadapt.NewApprovalNotifier(store).Notify(context.Background(), shadway.Notification{
		IdempotencyKey: "approval:" + taskID,
		Body:           "Approve?",
		Meta: map[string]string{
			"task_id": taskID, "workflow_id": "different-workflow", "resume_topic": "approval:" + taskID + ":0:0",
			"action":        `{"capability":"email.send","arguments":{},"consequence":"Send."}`,
			"action_digest": strings.Repeat("0", 64),
			"requested_at":  requestedAt.Format(time.RFC3339Nano),
			"expires_at":    requestedAt.Add(time.Hour).Format(time.RFC3339Nano),
		},
	})
	if err == nil {
		t.Fatal("routing substitution was accepted")
	}
}

func TestObserverProjectsStatusAndEmitsEvent(t *testing.T) {
	store, _, taskID := harness(t)
	ctx := context.Background()
	obs := runtimeadapt.NewObserver(store, fixedClock{t: time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)})

	// A wake starting moves created → working and emits one status_changed event.
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeStarted}); err != nil {
		t.Fatalf("Observe(started): %v", err)
	}
	head, err := store.GetMandate(ctx, taskID, mandateOrg(t, store, taskID), "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "working" {
		t.Errorf("status after WakeStarted = %q, want working", head.Status)
	}

	// The same event again is idempotent: status is already working, so no second
	// event and no error.
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeStarted}); err != nil {
		t.Fatalf("Observe(started) again: %v", err)
	}

	// Parking on an awaited event moves working → waiting_external and records what
	// the mandate is waiting on.
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeParked, Park: agent.ParkAwait}); err != nil {
		t.Fatalf("Observe(parked): %v", err)
	}
	head, _ = store.GetMandate(ctx, taskID, head.OrgID, "test")
	if head.Status != "waiting_external" {
		t.Errorf("status after park = %q, want waiting_external", head.Status)
	}
	if head.WaitingOn == nil || *head.WaitingOn == "" {
		t.Errorf("waiting_on after park = %v, want a reason", head.WaitingOn)
	}

	// Progress the person sees is derived from an action that executed, never from
	// anything the model narrated: a mailbox.send receipt renders as "Sent an
	// email to X".
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeStarted}); err != nil {
		t.Fatalf("Observe(started) after park: %v", err)
	}
	sent := shadway.Action{Name: "mailbox.send", Audience: []string{"alex@brightline.example"}}
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeProgress, Action: &sent, Result: &shadway.Result{OK: true}}); err != nil {
		t.Fatalf("Observe(progress): %v", err)
	}
	head, _ = store.GetMandate(ctx, taskID, head.OrgID, "test")
	if head.CurrentSummary != "Sent an email to alex@brightline.example." {
		t.Errorf("summary after progress = %q, want the action-derived line", head.CurrentSummary)
	}

	// Parking derives waiting_on from the park kind, never from a model note, and
	// keeps the last progress the person saw as the summary.
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeStarted}); err != nil {
		t.Fatalf("Observe(started) before park: %v", err)
	}
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeParked, Park: agent.ParkAwait}); err != nil {
		t.Fatalf("Observe(parked): %v", err)
	}
	head, _ = store.GetMandate(ctx, taskID, head.OrgID, "test")
	if head.WaitingOn == nil || *head.WaitingOn != "an external event" {
		t.Errorf("waiting_on = %v, want the generic external-event phrase", head.WaitingOn)
	}
	if head.CurrentSummary != "Sent an email to alex@brightline.example." {
		t.Errorf("summary after park = %q, want the last progress kept", head.CurrentSummary)
	}

	// A finish moves it to a terminal status; a later event cannot move it back.
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusDone, Summary: "Appointment booked"}); err != nil {
		t.Fatalf("Observe(finished): %v", err)
	}
	head, _ = store.GetMandate(ctx, taskID, head.OrgID, "test")
	if head.Status != "completed" {
		t.Errorf("status after finish = %q, want completed", head.Status)
	}
	if head.CurrentSummary != "Appointment booked" {
		t.Errorf("summary after finish = %q, want final outcome", head.CurrentSummary)
	}
	if err := obs.Observe(ctx, taskID, agent.WakeEvent{Kind: agent.WakeStarted}); err != nil {
		t.Fatalf("Observe after terminal: %v", err)
	}
	head, _ = store.GetMandate(ctx, taskID, head.OrgID, "test")
	if head.Status != "completed" {
		t.Errorf("terminal status moved to %q; a late wake must not resurrect it", head.Status)
	}
}

// mandateOrg reads a mandate's org id via the task ref, so the test can scope a
// GetMandate without threading the org through every call.
func mandateOrg(t *testing.T, s *storage.Store, taskID string) string {
	t.Helper()
	ref, err := s.TaskRef(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return ref.OrgID
}

// TestCompileRejectsUnpinnedTool proves the compiler refuses a proposal naming a
// tool the task does not hold with a *ProposalError (unknown_tool), not an
// infrastructure error — so the loop records an action.rejected and re-plans
// rather than dying, and the proposal never becomes an action.
func TestCompileRejectsUnpinnedTool(t *testing.T) {
	store, sig, taskID := harness(t)
	ctx := context.Background()
	task, err := runtimeadapt.NewStore(store, sig).LoadTask(ctx, taskID)
	if err != nil {
		t.Fatalf("LoadTask: %v", err)
	}

	compiler := runtimeadapt.NewActionResolver(store, nil)
	_, err = compiler.Compile(ctx, task, agent.State{}, shadway.ProposedAction{
		Name:   "mailbox.read_thread",
		Params: map[string]any{"to": []any{"x@example.com"}, "body": "hi"},
	})
	var pe *agent.ProposalError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *agent.ProposalError", err)
	}
	if pe.Reason != agent.RejectUnknownTool {
		t.Errorf("reason = %q, want unknown_tool", pe.Reason)
	}
}
