package mailboxbind

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// These integration tests prove the send store's two jobs against a real
// Postgres: give mailbox.send/reply their idempotent claim-and-promote record,
// and write the thread correlation that lets an inbound reply wake the sending
// task. The bridge is checked through the real ingress Correlator, so the write
// side and the read side are proven to agree — the reason this ships as an
// integration test rather than a unit test over a fake store.
func testStore(t *testing.T) (*storage.Store, *pgxpool.Pool) {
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
	return s, pool
}

// seedRunnableTask inserts the fixture chain LoadMandateForTask needs so the send
// store can resolve a task to its tenant, and returns the org and task ids (the
// first run's task id is the mandate id).
func seedRunnableTask(t *testing.T, s *storage.Store, pool *pgxpool.Pool) (orgID, taskID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Mailbox Org", "2026-08-12", []byte(`{}`)); err != nil {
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

// seedActiveInbox settles an email_inbox managed resource active with a Composio
// connection id — the state the correlator's account lookup accepts, so an
// inbound reply into this mailbox resolves to its tenant before any thread id is
// trusted. It returns the inbox's resource id.
func seedActiveInbox(t *testing.T, s *storage.Store, orgID, connectionID string) string {
	t.Helper()
	ctx := context.Background()
	res, err := s.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "email_inbox", Provider: "mailbox",
		IdempotencyKey: ids.New("prov"),
	})
	if err != nil {
		t.Fatalf("create inbox: %v", err)
	}
	if _, err := s.SettleManagedResource(ctx, res.ID, orgID, "test", storage.ManagedResourceSettlement{
		Status:     storage.ResourceActive,
		Attributes: []byte(`{"connection_id":"` + connectionID + `","address":"desk@org.example"}`),
	}); err != nil {
		t.Fatalf("activate inbox: %v", err)
	}
	return res.ID
}

func newSendRecord(taskID, key, action, threadID string) mailbox.SendRecord {
	return mailbox.SendRecord{
		IdempotencyKey: key, TaskID: taskID, Ref: "gmail|user|conn", Action: action,
		Status: storage.MailboxAttempting, ThreadID: threadID,
		To: []string{"customer@example.com"}, Subject: "hello",
		AttemptedAt: time.Now().UTC(),
	}
}

// TestSendPromotionWakesReplyThroughBridge is the headline test: a promoted send
// writes a thread correlation, and a reply arriving on that thread in the sending
// mailbox wakes the original task — the same-provider bridge, end to end.
func TestSendPromotionWakesReplyThroughBridge(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	st := &sendStore{store: s}

	orgID, taskID := seedRunnableTask(t, s, pool)
	connID := ids.New("conn")
	inbox := seedActiveInbox(t, s, orgID, connID)
	// A task sends only through the inbox pinned to it on first load.
	if _, err := s.PutTaskResourcePin(ctx, taskID, "mailbox", inbox); err != nil {
		t.Fatalf("pin inbox: %v", err)
	}
	key := "exec:" + taskID + ":0:0"
	threadID := ids.New("thr")

	rec := newSendRecord(taskID, key, "mailbox.send", "")
	claimed, inserted, err := st.ClaimSend(ctx, rec)
	if err != nil || !inserted {
		t.Fatalf("claim: inserted=%v err=%v", inserted, err)
	}
	if claimed.Status != storage.MailboxAttempting {
		t.Fatalf("claimed status = %q, want attempting", claimed.Status)
	}

	// The receipt: a send learns its thread only after dispatch.
	claimed.Status = storage.MailboxSent
	claimed.MessageID = ids.New("msg")
	claimed.ThreadID = threadID
	if err := st.PutSend(ctx, claimed); err != nil {
		t.Fatalf("promote: %v", err)
	}

	// A reply lands in the connected mailbox on that thread. The correlator scopes
	// by the account first, then resolves the thread key to the sending task.
	c := ingressadapt.NewCorrelator(s)
	gotTask, gotKey, err := c.Correlate(ctx, "mailbox", []string{"account:" + connID, "thread:" + threadID})
	if err != nil {
		t.Fatalf("correlate reply: %v", err)
	}
	if gotTask != taskID || gotKey != "thread:"+threadID {
		t.Fatalf("reply routed to %q/%q, want %q/thread:%s", gotTask, gotKey, taskID, threadID)
	}
}

// TestRejectedSendWritesNoBridge proves a definitively rejected send leaves no
// correlation: there is no delivered message for a reply to answer, so a later
// event on that thread is an orphan, not a spurious wake.
func TestRejectedSendWritesNoBridge(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	st := &sendStore{store: s}

	orgID, taskID := seedRunnableTask(t, s, pool)
	connID := ids.New("conn")
	seedActiveInbox(t, s, orgID, connID)
	key := "exec:" + taskID + ":0:0"
	threadID := ids.New("thr")

	rec := newSendRecord(taskID, key, "mailbox.reply", threadID)
	if _, _, err := st.ClaimSend(ctx, rec); err != nil {
		t.Fatalf("claim: %v", err)
	}
	rec.Status = storage.MailboxRejected
	rec.ErrorCode = "send_rejected"
	if err := st.PutSend(ctx, rec); err != nil {
		t.Fatalf("promote rejected: %v", err)
	}

	c := ingressadapt.NewCorrelator(s)
	gotTask, _, err := c.Correlate(ctx, "mailbox", []string{"account:" + connID, "thread:" + threadID})
	if err != nil {
		t.Fatalf("correlate: %v", err)
	}
	if gotTask != "" {
		t.Fatalf("rejected send routed a reply to %q, want orphan", gotTask)
	}
}

// TestClaimIsInsertOnceAndReplays proves the idempotency contract the channel
// relies on: a replayed claim returns the original record and does not insert a
// second, and a promoted record reads back with its recorded outcome.
func TestClaimIsInsertOnceAndReplays(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	st := &sendStore{store: s}

	_, taskID := seedRunnableTask(t, s, pool)
	key := "exec:" + taskID + ":0:0"

	if _, inserted, err := st.ClaimSend(ctx, newSendRecord(taskID, key, "mailbox.send", "")); err != nil || !inserted {
		t.Fatalf("first claim: inserted=%v err=%v", inserted, err)
	}
	drift := newSendRecord(taskID, key, "mailbox.send", "")
	drift.Subject = "tampered"
	replay, inserted, err := st.ClaimSend(ctx, drift)
	if err != nil {
		t.Fatalf("replay claim: %v", err)
	}
	if inserted {
		t.Fatal("replay must not insert a second record")
	}
	if replay.Subject != "hello" {
		t.Fatalf("replay overwrote the original subject: %q", replay.Subject)
	}

	replay.Status = storage.MailboxSent
	replay.MessageID = ids.New("msg")
	replay.ThreadID = ids.New("thr")
	if err := st.PutSend(ctx, replay); err != nil {
		t.Fatalf("promote: %v", err)
	}
	got, err := st.GetSend(ctx, key)
	if err != nil || got.Status != storage.MailboxSent || got.MessageID != replay.MessageID {
		t.Fatalf("read back = %+v err %v", got, err)
	}
}
