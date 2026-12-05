package ingressadapt_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// These are integration tests against a real Postgres. They self-skip when
// SHADWAYD_TEST_DATABASE_URL is unset and prove the correlator's tenant boundary
// end to end: the DB rows the ingress edge reads (inboxes, correlations, sends)
// are the real ones, not fakes, because the boundary is only meaningful against
// the actual scoping queries.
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
	// A second pool for the raw fixture inserts a full mandate needs (agent,
	// revision, actor) — rows without a public create path.
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return s, pool
}

// seedRunnableTask inserts the minimal fixture chain a correlation's task FK
// needs (org, actor, agent, revision, mandate, task) under a fresh org, and
// returns the org and task ids. task_id == mandate id, matching the first run.
func seedRunnableTask(t *testing.T, s *storage.Store, pool *pgxpool.Pool) (orgID, taskID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Ingress Org", "2026-08-12", []byte(`{}`)); err != nil {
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
	// LoadMandateForTask joins the authority version; the recorder reads it to
	// scope a routed event to its tenant and mandate.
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

// seedActiveInbox creates an email_inbox managed resource and settles it active
// with the given Composio connection id in attributes — the state the mailbox
// provisioner leaves on a connected inbox, and the only state the correlator's
// account lookup accepts. It returns the inbox's resource id.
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

// TestCorrelateMailboxTenantBoundary is the headline security test: an inbound
// reply carrying another tenant's RFC Message-ID in a forgeable In-Reply-To
// header must never wake that tenant's task. The same id, arriving in the
// mailbox that actually owns the correlation, routes normally — so the boundary
// is the account scope, not the id.
func TestCorrelateMailboxTenantBoundary(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	// Org B owns a sent thread: an active inbox and a bridge correlation keyed by
	// the RFC Message-ID of the mail it sent.
	orgB, taskB := seedRunnableTask(t, s, pool)
	connB := ids.New("conn")
	inboxB := seedActiveInbox(t, s, orgB, connB)
	if _, err := s.PutTaskResourcePin(ctx, taskB, "mailbox", inboxB); err != nil {
		t.Fatalf("pin inbox: %v", err)
	}
	rfcKey := "rfc822:" + ids.New("rfc") + "@mail.example"
	if err := s.PutCorrelation(ctx, orgB, "test", "mailbox", rfcKey, taskB); err != nil {
		t.Fatalf("seed bridge correlation: %v", err)
	}

	// Org A has its own connected inbox but no claim on that RFC id.
	orgA, _ := seedRunnableTask(t, s, pool)
	connA := ids.New("conn")
	seedActiveInbox(t, s, orgA, connA)

	// The attack: a message lands in org A's mailbox forging org B's RFC id.
	forged := []string{"account:" + connA, rfcKey, "thread:" + ids.New("thr")}
	gotTask, gotKey, err := c.Correlate(ctx, "mailbox", forged)
	if err != nil {
		t.Fatalf("correlate forged: %v", err)
	}
	if gotTask != "" {
		t.Fatalf("forged cross-tenant reply routed to %q via %q, want orphan", gotTask, gotKey)
	}

	// The legitimate reply — same RFC id, arriving in org B's own inbox — routes.
	legit := []string{"account:" + connB, rfcKey}
	gotTask, gotKey, err = c.Correlate(ctx, "mailbox", legit)
	if err != nil {
		t.Fatalf("correlate legit: %v", err)
	}
	if gotTask != taskB || gotKey != rfcKey {
		t.Fatalf("legit reply routed to %q/%q, want %q/%q", gotTask, gotKey, taskB, rfcKey)
	}
}

// TestCorrelateMailboxOnlyTheJobsInbox proves a reply wakes a job only when it
// arrives in the inbox the job sends from. A teammate copied on the thread gets
// the same message in their own inbox; that copy must not wake the job.
func TestCorrelateMailboxOnlyTheJobsInbox(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	orgID, taskID := seedRunnableTask(t, s, pool)
	connMine, connTeammate := ids.New("conn"), ids.New("conn")
	mine := seedActiveInbox(t, s, orgID, connMine)
	seedActiveInbox(t, s, orgID, connTeammate)
	if _, err := s.PutTaskResourcePin(ctx, taskID, "mailbox", mine); err != nil {
		t.Fatalf("pin inbox: %v", err)
	}
	threadKey := "thread:" + ids.New("thr")
	if err := s.PutCorrelation(ctx, orgID, "test", "mailbox", threadKey, taskID); err != nil {
		t.Fatalf("seed correlation: %v", err)
	}

	got, _, err := c.Correlate(ctx, "mailbox", []string{"account:" + connTeammate, threadKey})
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("a teammate's copy woke %q", got)
	}
	got, _, err = c.Correlate(ctx, "mailbox", []string{"account:" + connMine, threadKey})
	if err != nil {
		t.Fatal(err)
	}
	if got != taskID {
		t.Fatalf("the job's own inbox routed to %q, want %q", got, taskID)
	}
}

// TestCorrelateMailboxOrphanUnknownAccount proves an event whose account key
// names no active inbox is an orphan regardless of the ids it carries: with no
// resolvable tenant there is no scope to search, so nothing can wake.
func TestCorrelateMailboxOrphanUnknownAccount(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	orgB, taskB := seedRunnableTask(t, s, pool)
	seedActiveInbox(t, s, orgB, ids.New("conn"))
	rfcKey := "rfc822:" + ids.New("rfc") + "@mail.example"
	if err := s.PutCorrelation(ctx, orgB, "test", "mailbox", rfcKey, taskB); err != nil {
		t.Fatalf("seed correlation: %v", err)
	}

	keys := []string{"account:" + ids.New("conn"), rfcKey}
	gotTask, _, err := c.Correlate(ctx, "mailbox", keys)
	if err != nil {
		t.Fatalf("correlate: %v", err)
	}
	if gotTask != "" {
		t.Fatalf("unknown account routed to %q, want orphan", gotTask)
	}
}

// TestCorrelateEmailByProviderID proves a Resend delivery correlates to the send
// it concerns through the email_messages row keyed by the Resend id, and that an
// unknown id is a normal orphan rather than an error.
func TestCorrelateEmailByProviderID(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	orgID, taskID := seedRunnableTask(t, s, pool)
	key := ids.New("idem")
	providerID := "re_" + ids.New("msg")
	if _, _, err := s.ClaimEmailMessage(ctx, storage.NewEmailMessage{
		IdempotencyKey: key, OrgID: orgID, Mode: "test", TaskID: taskID,
		FromAddress: "agent@org.example", Recipients: []string{"customer@example.com"},
		Subject: "Hello", AttemptedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("claim email message: %v", err)
	}
	if _, err := s.PutEmailMessage(ctx, key, storage.EmailMessagePromotion{
		Status: storage.EmailSent, ProviderMessageID: providerID,
	}); err != nil {
		t.Fatalf("promote email message: %v", err)
	}

	gotTask, gotKey, err := c.Correlate(ctx, "email", []string{"message:" + providerID})
	if err != nil {
		t.Fatalf("correlate email: %v", err)
	}
	if gotTask != taskID || gotKey != "message:"+providerID {
		t.Fatalf("delivery routed to %q/%q, want %q", gotTask, gotKey, taskID)
	}

	gotTask, _, err = c.Correlate(ctx, "email", []string{"message:re_unknown"})
	if err != nil {
		t.Fatalf("correlate unknown: %v", err)
	}
	if gotTask != "" {
		t.Fatalf("unknown Resend id routed to %q, want orphan", gotTask)
	}
}
