package storage

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// notifyTeam is a live workspace with a task and the people who can hear
// about it. creator created the task; the others are members.
type notifyTeam struct {
	orgID     string
	mandateID string
	creator   string
	members   []string
}

// seedNotifyTeam inserts a live mandate created by the first of n federated
// people and returns their Clerk user ids.
func seedNotifyTeam(t *testing.T, s *Store, n int) notifyTeam {
	t.Helper()
	ctx := context.Background()
	team := notifyTeam{orgID: ids.New("org"), mandateID: ids.New("mnd")}
	if err := s.CreateOrganization(ctx, team.orgID, "Acme", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	var creatorActor string
	for i := range n {
		actorID, userID := ids.New("act"), ids.New("user")
		if _, err := s.pool.Exec(ctx, `insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'live','human',$3)`, actorID, team.orgID, userID); err != nil {
			t.Fatalf("seed actor: %v", err)
		}
		if _, err := s.pool.Exec(ctx, `insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk',$1,$2,$3)`, userID, team.orgID, actorID); err != nil {
			t.Fatalf("seed federated user: %v", err)
		}
		if i == 0 {
			team.creator, creatorActor = userID, actorID
		}
		team.members = append(team.members, userID)
	}
	agentID, revID := ids.New("agt"), ids.New("agr")
	if _, err := s.pool.Exec(ctx, `insert into agents (id, org_id, mode, name, model) values ($1,$2,'live','A','anthropic/claude-x')`, agentID, team.orgID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, revID, agentID); err != nil {
		t.Fatalf("seed agent revision: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		values ($1,$2,'live',$3,$4,'Reconcile the Q3 invoices','working',$5)`, team.mandateID, team.orgID, agentID, revID, creatorActor); err != nil {
		t.Fatalf("seed mandate: %v", err)
	}
	return team
}

func (team notifyTeam) event(mode string, ty outbox.Type, data string) outbox.Event {
	return outbox.Event{
		OrgID: team.orgID, Mode: mode, MandateID: team.mandateID, Type: ty,
		Data: []byte(data), OccurredAt: time.Now().UTC(), DedupeKey: ids.New("ded"),
	}
}

// recipients lists who got a delivery for the org's events of kind, sorted.
func notificationRecipients(t *testing.T, s *Store, orgID, kind string) []string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(),
		`select user_id from notification_deliveries where org_id = $1 and kind = $2 order by user_id`, orgID, kind)
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan delivery: %v", err)
		}
		out = append(out, id)
	}
	return out
}

func sorted(values ...string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNotificationPreferencesDefaultAndUpsert(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	team := seedNotifyTeam(t, s, 1)

	if _, err := s.NotificationPreferences(ctx, team.orgID, team.creator); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unsaved preferences err = %v, want ErrNotFound", err)
	}
	saved, err := s.PutNotificationPreferences(ctx, team.orgID, team.creator, NotificationPreferences{Approvals: "mine", TaskFinished: "all", TaskFailed: "off"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Approvals != "mine" || saved.TaskFinished != "all" || saved.TaskFailed != "off" || saved.UpdatedAt.IsZero() {
		t.Fatalf("saved = %+v", saved)
	}
	if _, err := s.PutNotificationPreferences(ctx, team.orgID, team.creator, NotificationPreferences{Approvals: "all", TaskFinished: "off", TaskFailed: "mine"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.NotificationPreferences(ctx, team.orgID, team.creator)
	if err != nil {
		t.Fatal(err)
	}
	if got.Approvals != "all" || got.TaskFinished != "off" || got.TaskFailed != "mine" {
		t.Fatalf("after second put = %+v", got)
	}
	if _, err := s.PutNotificationPreferences(ctx, team.orgID, team.creator, NotificationPreferences{Approvals: "loud", TaskFinished: "off", TaskFailed: "off"}); err == nil {
		t.Fatal("unknown level accepted by the table")
	}
}

func TestReserveNotificationTestRateLimits(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	team := seedNotifyTeam(t, s, 1)
	now := time.Now().UTC()

	cases := []struct {
		name string
		at   time.Time
		want bool
	}{
		{name: "first", at: now, want: true},
		{name: "within a minute", at: now.Add(30 * time.Second), want: false},
		{name: "after a minute", at: now.Add(61 * time.Second), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ReserveNotificationTest(ctx, team.orgID, team.creator, tc.at, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("reserved = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppendEventEnqueuesNotificationsByPreference(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	team := seedNotifyTeam(t, s, 4)
	creator, defaults, muted, watcher := team.members[0], team.members[1], team.members[2], team.members[3]
	if _, err := s.PutNotificationPreferences(ctx, team.orgID, muted, NotificationPreferences{Approvals: "off", TaskFinished: "off", TaskFailed: "off"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutNotificationPreferences(ctx, team.orgID, watcher, NotificationPreferences{Approvals: "mine", TaskFinished: "all", TaskFailed: "all"}); err != nil {
		t.Fatal(err)
	}

	approval := team.event("live", outbox.TypeMandateApprovalRequested, `{"approval":{"id":"apr_x"}}`)
	events := []outbox.Event{
		approval,
		approval, // an at-least-once producer's retry: same dedupe key
		team.event("live", outbox.TypeMandateStatusChanged, `{"mandate":{"status":"completed"}}`),
		team.event("live", outbox.TypeMandateStatusChanged, `{"mandate":{"status":"failed"}}`),
		// Neither a non-terminal move nor an unrelated type emails anyone.
		team.event("live", outbox.TypeMandateStatusChanged, `{"mandate":{"status":"working"}}`),
		team.event("live", outbox.TypeMandateProgress, `{"mandate":{"status":"completed"}}`),
	}
	for _, ev := range events {
		if err := s.AppendEvent(ctx, ev); err != nil {
			t.Fatalf("append %s: %v", ev.Type, err)
		}
	}

	cases := []struct {
		kind string
		want []string
	}{
		// Approvals default to everyone; "mine" matches only the creator.
		{kind: NotificationApproval, want: sorted(creator, defaults)},
		// Finished defaults to off, so only the "all" watcher hears.
		{kind: NotificationTaskFinished, want: sorted(watcher)},
		// Failed defaults to "mine": the creator, plus the "all" watcher.
		{kind: NotificationTaskFailed, want: sorted(creator, watcher)},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			if got := notificationRecipients(t, s, team.orgID, tc.kind); !equalStrings(got, tc.want) {
				t.Fatalf("recipients = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppendEventSkipsNotificationsInTestMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	team := seedNotifyTeam(t, s, 2)
	if err := s.AppendEvent(ctx, team.event("test", outbox.TypeMandateApprovalRequested, `{"approval":{"id":"apr_x"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := notificationRecipients(t, s, team.orgID, NotificationApproval); len(got) != 0 {
		t.Fatalf("test-mode approval queued email for %v", got)
	}
}

// claimEpoch places this test's deliveries in their own slice of time, so a
// claim cannot pick up rows other tests in the shared database left due now.
var claimEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func TestClaimNotificationDeliveryLeasesAndSettles(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	team := seedNotifyTeam(t, s, 1)
	// Retire rows an earlier, interrupted run left in this epoch.
	if _, err := s.pool.Exec(ctx, `update notification_deliveries set status = 'skipped'
		where status = 'pending' and next_attempt_at < $1`, claimEpoch.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, team.event("live", outbox.TypeMandateStatusChanged, `{"mandate":{"status":"failed"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update notification_deliveries set next_attempt_at = $2 where org_id = $1`, team.orgID, claimEpoch); err != nil {
		t.Fatal(err)
	}

	now := claimEpoch.Add(time.Second)
	claimed, err := s.ClaimNotificationDelivery(ctx, "lease-1", now, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claimed.UserID != team.creator || claimed.Kind != NotificationTaskFailed || claimed.Attempts != 1 ||
		claimed.OrgName != "Acme" || claimed.Objective != "Reconcile the Q3 invoices" || claimed.MandateID != team.mandateID {
		t.Fatalf("claimed = %+v", claimed)
	}
	if _, err := s.ClaimNotificationDelivery(ctx, "lease-2", now, now.Add(time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second claim under a live lease err = %v, want ErrNotFound", err)
	}
	if err := s.SettleNotificationDelivery(ctx, claimed.ID, "stale", NotificationOutcome{Status: NotificationSent}, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("settle with the wrong lease err = %v, want ErrNotFound", err)
	}

	retryAt := now.Add(time.Minute)
	if err := s.SettleNotificationDelivery(ctx, claimed.ID, "lease-1", NotificationOutcome{Status: NotificationPending, Detail: "provider down", NextAttemptAt: &retryAt}, now); err != nil {
		t.Fatalf("schedule retry: %v", err)
	}
	if _, err := s.ClaimNotificationDelivery(ctx, "lease-3", now.Add(30*time.Second), now.Add(time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim before the retry is due err = %v, want ErrNotFound", err)
	}
	later := retryAt.Add(time.Second)
	again, err := s.ClaimNotificationDelivery(ctx, "lease-4", later, later.Add(time.Minute))
	if err != nil {
		t.Fatalf("claim retry: %v", err)
	}
	if again.ID != claimed.ID || again.Attempts != 2 {
		t.Fatalf("retry claim = %+v, want %s attempt 2", again, claimed.ID)
	}
	if err := s.SettleNotificationDelivery(ctx, again.ID, "lease-4", NotificationOutcome{Status: NotificationSent}, later); err != nil {
		t.Fatalf("settle sent: %v", err)
	}
	var status string
	var sentAt *time.Time
	if err := s.pool.QueryRow(ctx, `select status, sent_at from notification_deliveries where id = $1`, again.ID).Scan(&status, &sentAt); err != nil {
		t.Fatal(err)
	}
	if status != NotificationSent || sentAt == nil {
		t.Fatalf("status = %s sent_at = %v, want sent with a time", status, sentAt)
	}
}
