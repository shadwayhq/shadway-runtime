package storage

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// reopenFixture is a completed job that texted a contact, plus the contact's
// new text, claimed for routing.
type reopenFixture struct {
	orgID, mandateID string
	conv             Conversation
	msg              ConversationMessage
}

func seedReopen(t *testing.T, s *Store) reopenFixture {
	t.Helper()
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	mandateID := seedConversationMandate(t, s, orgID, agentID)
	seedTask(t, s, orgID, mandateID, mandateID, 1)
	if _, err := s.pool.Exec(ctx,
		`update tasks set state = '{"status":"done","history":[{"id":"e1"}]}' where task_id = $1`, mandateID); err != nil {
		t.Fatal(err)
	}
	to := randE164(t)
	at := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	conv, err := s.OpenOutboundConversation(ctx, OutboundOpen{
		OrgID: orgID, Mode: "test", MandateID: mandateID, WorkspaceAddress: pn.E164, ContactAddress: to, At: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, mandateID); err != nil {
		t.Fatal(err)
	}
	rec := inboundRecord(pn.E164, to, "Is Tuesday still ok?")
	if _, err := s.RecordInbound(ctx, rec); err != nil {
		t.Fatal(err)
	}
	now := rec.RouteAt.Add(time.Minute)
	for {
		m, err := s.ClaimInboundMessage(ctx, ids.New("rtl"), now, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if m.ConversationID == conv.ID {
			return reopenFixture{orgID: orgID, mandateID: mandateID, conv: conv, msg: m}
		}
	}
}

func reopenCommand(f reopenFixture, token string) ReopenCommand {
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	expires := at.Add(24 * time.Hour)
	return ReopenCommand{
		MandateID: f.mandateID, OrgID: f.orgID, Mode: "test",
		ExpectedStatus: "completed", ExpectedVersion: 1,
		Authority: []byte(`{}`), SignedDocument: []byte(`{"signed":true}`), ExpiresAt: &expires,
		Summary: "Reopened.", At: at,
		Event: outbox.Event{OrgID: f.orgID, Mode: "test", MandateID: f.mandateID,
			Type: outbox.TypeMandateStatusChanged, Data: []byte(`{}`), OccurredAt: at},
		Seed: func(state []byte) ([]byte, error) {
			return []byte(`{"status":"done","pending_wake":{"approved":false}}`), nil
		},
		Message: SettleLease{ID: f.msg.ID, LeaseToken: token, ConversationID: f.conv.ID, Disposition: "reopened"},
	}
}

// TestReopenMandateCommitsWithItsMessage proves a reopen moves the job back
// to created under a new authority version and expiry, prepares the next run
// with the seeded state, and settles the triggering text, all at once.
func TestReopenMandateCommitsWithItsMessage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	f := seedReopen(t, s)
	cmd := reopenCommand(f, f.msg.LeaseToken)
	cmd.ActorID, _ = s.OrganizationActor(ctx, f.orgID, "test", "Inbound messages")

	taskID, err := s.ReopenMandate(ctx, cmd)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if taskID != f.mandateID+"/r2" {
		t.Errorf("task = %q, want run 2", taskID)
	}
	var status string
	var version int32
	var expires time.Time
	if err := s.pool.QueryRow(ctx, `select status, authority_version, expires_at from mandates where id = $1`, f.mandateID).
		Scan(&status, &version, &expires); err != nil {
		t.Fatal(err)
	}
	if status != "created" || version != 2 || !expires.Equal(*cmd.ExpiresAt) {
		t.Errorf("mandate = %s v%d expires %v", status, version, expires)
	}
	var state string
	if err := s.pool.QueryRow(ctx, `select state::text from tasks where task_id = $1`, taskID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state == "" || !strings.Contains(state, "pending_wake") {
		t.Errorf("new run state = %s, want the seeded pending wake", state)
	}
	var route, disposition, mandate string
	if err := s.pool.QueryRow(ctx, `select route_status, route_disposition, mandate_id from conversation_messages where id = $1`, f.msg.ID).
		Scan(&route, &disposition, &mandate); err != nil {
		t.Fatal(err)
	}
	if route != RouteRouted || disposition != "reopened" || mandate != f.mandateID {
		t.Errorf("message = %s/%s/%s", route, disposition, mandate)
	}
	ids, err := s.ListCreatedMandateTaskIDs(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ids, taskID) {
		t.Errorf("reconciler would not restart %s: it must see the newest run", taskID)
	}
}

// TestReopenMandateLostLeaseWritesNothing proves a reopen whose routing lease
// was lost rolls back entirely: the job stays finished and no run is added.
func TestReopenMandateLostLeaseWritesNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	f := seedReopen(t, s)
	cmd := reopenCommand(f, "rtl_stale")
	cmd.ActorID, _ = s.OrganizationActor(ctx, f.orgID, "test", "Inbound messages")

	if _, err := s.ReopenMandate(ctx, cmd); !errors.Is(err, ErrReopenLost) {
		t.Fatalf("err = %v, want ErrReopenLost", err)
	}
	var status string
	var runs int
	if err := s.pool.QueryRow(ctx,
		`select m.status, (select count(*) from tasks where mandate_id = m.id) from mandates m where m.id = $1`, f.mandateID).
		Scan(&status, &runs); err != nil {
		t.Fatal(err)
	}
	if status != "completed" || runs != 1 {
		t.Errorf("after a lost reopen: status %s with %d runs, want completed with 1", status, runs)
	}
}

// TestOrganizationActorIsOnePerScope proves minting is idempotent.
func TestOrganizationActorIsOnePerScope(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	a, err := s.OrganizationActor(ctx, orgID, "test", "Inbound messages")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.OrganizationActor(ctx, orgID, "test", "Inbound messages")
	if err != nil || a != b {
		t.Errorf("second mint = %q (%v), want %q", b, err, a)
	}
}
