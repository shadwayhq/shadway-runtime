package notify

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// dispatchEpoch keeps this test's deliveries in their own slice of time, so
// draining the shared database's global outbox only reaches rows it created.
var dispatchEpoch = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

// TestDispatchEndToEnd appends real events and drains the real outbox with a
// fake sender, proving who gets which email for mine, all and off.
func TestDispatchEndToEnd(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `update notification_deliveries set status = 'skipped'
		where status = 'pending' and next_attempt_at < $1`, dispatchEpoch.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	orgID, mandateID := ids.New("org"), ids.New("mnd")
	if err := store.CreateOrganization(ctx, orgID, "Acme", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	users := map[string]string{} // role -> Clerk user id
	actors := map[string]string{}
	for _, role := range []string{"creator", "member", "muted", "ghost"} {
		users[role], actors[role] = ids.New("user"), ids.New("act")
		mustExec(t, pool, `insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'live','human',$3)`, actors[role], orgID, role)
		mustExec(t, pool, `insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk',$1,$2,$3)`, users[role], orgID, actors[role])
	}
	if _, err := store.PutNotificationPreferences(ctx, orgID, users["muted"], storage.NotificationPreferences{Approvals: "off", TaskFinished: "off", TaskFailed: "off"}); err != nil {
		t.Fatal(err)
	}
	agentID, revID, approvalID := ids.New("agt"), ids.New("agr"), ids.New("apr")
	mustExec(t, pool, `insert into agents (id, org_id, mode, name, model) values ($1,$2,'live','A','anthropic/claude-x')`, agentID, orgID)
	mustExec(t, pool, `insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, revID, agentID)
	mustExec(t, pool, `insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		values ($1,$2,'live',$3,$4,'Reconcile the Q3 invoices','working',$5)`, mandateID, orgID, agentID, revID, actors["creator"])
	mustExec(t, pool, `insert into approvals (id, org_id, mode, mandate_id, question, action, workflow_id, resume_topic, expires_at, notification_key, action_digest)
		values ($1,$2,'live',$3,'Pay the invoice?','{}','wf',$4,now() + interval '1 day',$4,'digest')`, approvalID, orgID, mandateID, ids.New("topic"))

	for _, ev := range []outbox.Event{
		{Type: outbox.TypeMandateApprovalRequested, Data: []byte(`{"approval":{"id":"` + approvalID + `","question":"Pay the invoice?","action":{"capability":"payments.send","consequence":"Pays USD 1,200.","arguments":{"iban":"DE0012345678"}}}}`)},
		{Type: outbox.TypeMandateStatusChanged, Data: []byte(`{"mandate":{"status":"failed","current_state":{"summary":"Bank login failed."}}}`)},
	} {
		ev.OrgID, ev.Mode, ev.MandateID, ev.OccurredAt, ev.DedupeKey = orgID, "live", mandateID, time.Now().UTC(), ids.New("ded")
		if err := store.AppendEvent(ctx, ev); err != nil {
			t.Fatalf("append %s: %v", ev.Type, err)
		}
	}
	mustExec(t, pool, `update notification_deliveries set next_attempt_at = $2 where org_id = $1`, orgID, dispatchEpoch)

	sender := &fakeSender{}
	emails := fakeEmails{byUser: map[string]string{
		users["creator"]: "creator@example.com", users["member"]: "member@example.com", users["muted"]: "muted@example.com",
	}}
	d := NewDispatcher(DispatcherConfig{
		Store: store, Sender: sender, Emails: emails, Members: fakeMembers{}, AppBaseURL: "https://app.example.com",
		Clock: fixedClock{dispatchEpoch.Add(time.Second)}, Logger: discardLogger(),
	})
	d.drain(ctx)

	var got []string
	for _, m := range sender.sent {
		if strings.Contains(m.Text, "DE0012345678") || strings.Contains(m.HTML, "DE0012345678") {
			t.Errorf("email to %s includes an action argument", m.To)
		}
		got = append(got, m.To+" "+strings.SplitN(m.Subject, ":", 2)[0])
	}
	sort.Strings(got)
	want := []string{
		"creator@example.com Approval needed",
		"creator@example.com Task failed",
		"member@example.com Approval needed",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	var ghostStatus string
	if err := pool.QueryRow(ctx, `select status from notification_deliveries where org_id = $1 and user_id = $2`, orgID, users["ghost"]).Scan(&ghostStatus); err != nil {
		t.Fatal(err)
	}
	if ghostStatus != storage.NotificationSkipped {
		t.Fatalf("person without an email: status %s, want skipped", ghostStatus)
	}
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
