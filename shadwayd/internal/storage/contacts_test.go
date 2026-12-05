package storage

import (
	"context"
	"testing"
	"time"
)

// TestContactDetailAndMessagePaging covers the contact page reads: a contact
// with its claimed identity and thread, and a thread paged back in time.
func TestContactDetailAndMessagePaging(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	from := randE164(t)
	base := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	var first InboundResult
	for i := range 5 {
		rec := inboundRecord(pn.E164, from, "message")
		rec.OccurredAt = base.Add(time.Duration(i) * time.Minute)
		got, err := s.RecordInbound(ctx, rec)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = got
		}
	}

	d, err := s.GetContactDetail(ctx, first.Identity.ContactID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Identities) != 1 || d.Identities[0].Value != from || d.Identities[0].Status != IdentityClaimed {
		t.Errorf("identities = %+v", d.Identities)
	}
	if len(d.Conversations) != 1 || d.Conversations[0].ID != first.Conversation.ID {
		t.Errorf("conversations = %+v", d.Conversations)
	}
	if _, err := s.GetContactDetail(ctx, first.Identity.ContactID, orgID, "live"); err != ErrNotFound {
		t.Errorf("contact leaked across modes: %v", err)
	}

	newest, err := s.ListConversationMessagesPage(ctx, first.Conversation.ID, nil, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(newest) != 2 || !newest[0].OccurredAt.Equal(base.Add(4*time.Minute)) || !newest[1].OccurredAt.Before(newest[0].OccurredAt) {
		t.Fatalf("newest page = %+v, want the last two, newest first", newest)
	}
	last := newest[1]
	older, err := s.ListConversationMessagesPage(ctx, first.Conversation.ID, &last.OccurredAt, last.ID, 10)
	if err != nil || len(older) != 3 {
		t.Errorf("older page = %d messages (%v), want 3", len(older), err)
	}
}
