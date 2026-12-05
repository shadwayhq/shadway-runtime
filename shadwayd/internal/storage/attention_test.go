package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// seedLiveInbound records a live-mode text to a fresh workspace number with
// one member who has default preferences, and returns its conversation.
func seedLiveInbound(t *testing.T, s *Store) (InboundResult, string) {
	t.Helper()
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	res, err := s.CreateManagedResource(ctx, NewManagedResource{
		OrgID: orgID, Mode: "live", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	pn, err := s.CreatePhoneNumber(ctx, NewPhoneNumber{
		OrgID: orgID, Mode: "live", ResourceID: res.ID, E164: randE164(t), AssignmentStatus: PhoneAvailable,
	})
	if err != nil {
		t.Fatal(err)
	}
	actorID, userID := ids.New("act"), "user_"+ids.New("u")
	if _, err := s.pool.Exec(ctx,
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'live','human','Member')`, actorID, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk',$1,$2,$3)`,
		userID, orgID, actorID); err != nil {
		t.Fatal(err)
	}
	rec, err := s.RecordInbound(ctx, inboundRecord(pn.E164, randE164(t), "Is anyone there?"))
	if err != nil {
		t.Fatal(err)
	}
	return rec, userID
}

// TestRaiseAttentionFoldsAndEmailsOnce proves an unhandled text opens one
// item and queues one email per member, and that later texts fold into the
// open item without paging anyone again.
func TestRaiseAttentionFoldsAndEmailsOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	rec, userID := seedLiveInbound(t, s)

	item, created, err := s.RaiseAttention(ctx, AttentionRaise{Conversation: rec.Conversation, MessageID: rec.Message.ID, Summary: "Unanswered text"})
	if err != nil || !created || item.Status != AttentionOpen || item.MessageCount != 1 {
		t.Fatalf("item=%+v created=%v err=%v", item, created, err)
	}
	again, created, err := s.RaiseAttention(ctx, AttentionRaise{Conversation: rec.Conversation, Summary: "Asked for a person"})
	if err != nil || created || again.ID != item.ID || again.MessageCount != 2 || again.Summary != "Asked for a person" {
		t.Fatalf("second raise = %+v created=%v err=%v", again, created, err)
	}

	var deliveries int
	if err := s.pool.QueryRow(ctx,
		`select count(*) from notification_deliveries where attention_item_id = $1 and user_id = $2 and kind = 'inbound_message'`,
		item.ID, userID).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Errorf("queued %d emails, want 1", deliveries)
	}

	// The dispatcher's claim carries the item, not an event.
	now := time.Now().UTC().Add(time.Minute)
	for {
		d, err := s.ClaimNotificationDelivery(ctx, ids.New("ntl"), now, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if d.Attention == nil || d.Attention.ItemID != item.ID {
			continue
		}
		if d.EventID != "" || d.Attention.Status != AttentionOpen || d.Attention.ContactAddress != rec.Conversation.ContactAddress ||
			d.Attention.MessageCount != 2 {
			t.Errorf("claimed = %+v / %+v", d, d.Attention)
		}
		break
	}

	resolved, err := s.ResolveAttentionItem(ctx, item.ID, rec.Conversation.OrgID, "live", "act_person", now)
	if err != nil || resolved.Status != AttentionResolved || resolved.ResolvedAt == nil {
		t.Fatalf("resolve = %+v err=%v", resolved, err)
	}
	if _, created, err := s.RaiseAttention(ctx, AttentionRaise{Conversation: rec.Conversation, Summary: "New text"}); err != nil || !created {
		t.Errorf("a text after resolution must open a new item: created=%v err=%v", created, err)
	}
	open, err := s.ListAttentionItems(ctx, rec.Conversation.OrgID, "live", AttentionFilter{Status: AttentionOpen}, 10)
	if err != nil || len(open) != 1 || open[0].ID == item.ID {
		t.Errorf("open items = %+v err=%v", open, err)
	}
}

// TestConversationHandoffAndIntakeCounts covers the intake policy reads.
func TestConversationHandoffAndIntakeCounts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	intake := seedConversationMandate(t, s, orgID, agentID)
	other := seedConversationMandate(t, s, orgID, agentID)
	rec, err := s.RecordInbound(ctx, inboundRecord(pn.E164, randE164(t), "hi"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	if err := s.LinkConversationJob(ctx, rec.Conversation, intake, "intake", start); err != nil {
		t.Fatal(err)
	}
	handed, err := s.HasConversationHandoff(ctx, rec.Conversation.ID, intake, start)
	if err != nil || handed {
		t.Fatalf("handed off before anything happened: %v %v", handed, err)
	}
	if err := s.LinkConversationJob(ctx, rec.Conversation, other, "participant", start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if handed, err := s.HasConversationHandoff(ctx, rec.Conversation.ID, intake, start); err != nil || !handed {
		t.Errorf("a job linked after intake started is a handoff: %v %v", handed, err)
	}
	n, err := s.CountIntakeJobsSince(ctx, orgID, "test", start.Add(-time.Hour))
	if err != nil || n != 1 {
		t.Errorf("intake jobs = %d err=%v, want 1", n, err)
	}
	own, err := s.IsWorkspaceNumber(ctx, pn.E164)
	if err != nil || !own {
		t.Errorf("IsWorkspaceNumber(%s) = %v, %v", pn.E164, own, err)
	}
}
