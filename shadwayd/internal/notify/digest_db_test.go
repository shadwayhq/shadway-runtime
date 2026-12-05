package notify

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestDailyDigestEndToEnd opts people in, raises routed and unrouted
// approvals, and runs the digest pass twice: only people who opted in get a
// digest, only of what waits on them, only after the hour, and only once.
func TestDailyDigestEndToEnd(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pool := dbtest.Pool(t)

	orgID, mandateID := ids.New("org"), ids.New("mnd")
	if err := store.CreateOrganization(ctx, orgID, "Acme", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	users, actors := map[string]string{}, map[string]string{}
	for _, who := range []string{"finance", "ops", "quiet"} {
		users[who], actors[who] = ids.New("user"), ids.New("act")
		mustExec(t, pool, `insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'live','human',$3)`, actors[who], orgID, who)
		mustExec(t, pool, `insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk',$1,$2,$3)`, users[who], orgID, actors[who])
	}
	for _, who := range []string{"finance", "ops"} {
		if _, err := store.PutNotificationPreferences(ctx, orgID, users[who], storage.NotificationPreferences{
			Approvals: "all", TaskFinished: "off", TaskFailed: "off", ApprovalDigest: "daily",
		}); err != nil {
			t.Fatal(err)
		}
	}
	agentID, revID := ids.New("agt"), ids.New("agr")
	mustExec(t, pool, `insert into agents (id, org_id, mode, name, model) values ($1,$2,'live','A','anthropic/claude-x')`, agentID, orgID)
	mustExec(t, pool, `insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, revID, agentID)
	mustExec(t, pool, `insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		values ($1,$2,'live',$3,$4,'Pay the invoices','working',$5)`, mandateID, orgID, agentID, revID, actors["finance"])

	now := time.Date(2031, 3, 4, 8, 0, 0, 0, time.UTC)
	approval := func(capability, audience, routedTo string) string {
		id := ids.New("apr")
		mustExec(t, pool, `insert into approvals (id, org_id, mode, mandate_id, question, action, workflow_id, resume_topic,
			requested_at, expires_at, metadata, notification_key, action_digest, audience)
			values ($1,$2,'live',$3,'Pay it?',$4,$3,$5,$6,$7,'{}',$8,'d',$9)`,
			id, orgID, mandateID, `{"capability":"`+capability+`","arguments":{},"consequence":"c"}`,
			"approval:"+id, now.Add(-time.Hour), now.Add(time.Hour), "notify:"+id, []string{audience})
		if routedTo != "" {
			mustExec(t, pool, `insert into approval_routes (id, org_id, mode, approval_id, assignee_kind, assignee_ref, route)
				values ($1,$2,'live',$3,'person',$4,'{}')`, ids.New("rte"), orgID, id, routedTo)
		}
		return id
	}
	mine1 := approval("email.send", "ap@vendor.com", users["finance"])
	mine2 := approval("email.send", "ar@vendor.com", users["finance"])
	opsOnly := approval("phone.call", "+15550100", users["ops"])
	anyone := approval("sms.send", "+15550199", "")

	sender := new(fakeSender)
	loop := NewApprovalLoop(ApprovalLoopConfig{
		Clock: fixedClock{now}, Logger: discardLogger(), Digests: store, Sender: sender,
		Emails:  fakeEmails{byUser: map[string]string{users["finance"]: "fin@acme.com", users["ops"]: "ops@acme.com", users["quiet"]: "q@acme.com"}},
		Members: fakeMembers{}, AppBaseURL: "https://app.example.com", DigestHourUTC: 9,
	})
	loop.SendDigests(ctx)
	if len(sender.sent) != 0 {
		t.Fatalf("sent %d digests before the hour", len(sender.sent))
	}

	loop.cfg.Clock = fixedClock{now.Add(2 * time.Hour)}
	loop.SendDigests(ctx)
	loop.SendDigests(ctx)
	byAddress := map[string]Message{}
	for _, m := range sender.sent {
		if _, dup := byAddress[m.To]; dup {
			t.Fatalf("%s got two digests", m.To)
		}
		byAddress[m.To] = m
	}
	if _, ok := byAddress["q@acme.com"]; ok {
		t.Fatal("a person who never opted in got a digest")
	}
	fin, ops := byAddress["fin@acme.com"], byAddress["ops@acme.com"]
	if !strings.Contains(fin.Text, mine1) || !strings.Contains(fin.Text, mine2) || !strings.Contains(fin.Text, anyone) ||
		strings.Contains(fin.Text, opsOnly) || !strings.Contains(fin.Text, "2 × email.send for vendor.com") {
		t.Fatalf("finance digest:\n%s", fin.Text)
	}
	if !strings.Contains(ops.Text, opsOnly) || strings.Contains(ops.Text, mine1) {
		t.Fatalf("ops digest:\n%s", ops.Text)
	}
	if !strings.HasPrefix(fin.IdempotencyKey, "digest:"+orgID+":") {
		t.Fatalf("idempotency key = %q", fin.IdempotencyKey)
	}
}
