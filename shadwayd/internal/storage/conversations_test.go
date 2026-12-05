package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func inboundRecord(to, from, body string) InboundRecord {
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	return InboundRecord{
		ProviderMessageID: ids.New("msg"), WorkspaceAddress: to, ContactAddress: from,
		Body: body, OccurredAt: at, RouteAt: at.Add(8 * time.Second),
	}
}

// TestRecordInboundScopesToWorkspaceNumber proves the tenant comes from the
// number the text reached: the first text from an unknown sender creates a
// claimed contact and a conversation, and the message waits in the routing
// queue with its text.
func TestRecordInboundScopesToWorkspaceNumber(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	from := randE164(t)

	got, err := s.RecordInbound(ctx, inboundRecord(pn.E164, from, "Is Tuesday ok?"))
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if got.Duplicate {
		t.Fatal("first delivery reported as duplicate")
	}
	c := got.Conversation
	if c.OrgID != orgID || c.Mode != "test" || c.PhoneNumberID != pn.ID || c.ContactAddress != from || c.Consent != ConsentUnknown {
		t.Errorf("conversation = %+v", c)
	}
	if got.Identity.Status != IdentityClaimed || got.Identity.Value != from || got.Identity.ContactID != c.ContactID {
		t.Errorf("identity = %+v, want claimed %s", got.Identity, from)
	}
	m := got.Message
	if m.Body != "Is Tuesday ok?" || m.Direction != DirectionInbound || m.RouteStatus != RoutePending {
		t.Errorf("message = %+v", m)
	}
}

// TestRecordInboundReusesContactAndConversation proves a second text from the
// same sender lands in the same thread, and a redelivery writes nothing.
func TestRecordInboundReusesContactAndConversation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	from := randE164(t)

	first, err := s.RecordInbound(ctx, inboundRecord(pn.E164, from, "hi"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.RecordInbound(ctx, inboundRecord(pn.E164, from, "one more thing"))
	if err != nil {
		t.Fatal(err)
	}
	if second.Conversation.ID != first.Conversation.ID || second.Identity.ContactID != first.Identity.ContactID {
		t.Errorf("second text opened a new thread: %s vs %s", second.Conversation.ID, first.Conversation.ID)
	}

	redelivered := inboundRecord(pn.E164, from, "hi")
	redelivered.ProviderMessageID = first.Message.ProviderMessageID
	dup, err := s.RecordInbound(ctx, redelivered)
	if err != nil {
		t.Fatal(err)
	}
	if !dup.Duplicate {
		t.Error("redelivery was recorded twice")
	}
}

// TestRecordInboundUnknownNumber proves a text to a number no workspace holds
// is refused rather than attached to anyone.
func TestRecordInboundUnknownNumber(t *testing.T) {
	s := testStore(t)
	_, err := s.RecordInbound(context.Background(), inboundRecord(randE164(t), randE164(t), "hi"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestClaimInboundSerializesAConversation proves one thread is routed by one
// worker at a time, oldest first: while the first text is leased the second
// is not claimable, and it becomes claimable once the first settles.
func TestClaimInboundSerializesAConversation(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	from := randE164(t)

	first := inboundRecord(pn.E164, from, "first")
	second := inboundRecord(pn.E164, from, "second")
	second.OccurredAt = first.OccurredAt.Add(time.Second)
	a, err := s.RecordInbound(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.RecordInbound(ctx, second)
	if err != nil {
		t.Fatal(err)
	}

	now := first.RouteAt.Add(time.Minute)
	claimFor := func() (ConversationMessage, bool) {
		t.Helper()
		// Other tests share the database; skip their messages.
		for {
			m, err := s.ClaimInboundMessage(ctx, ids.New("rtl"), now, now.Add(time.Minute))
			if errors.Is(err, ErrNotFound) {
				return ConversationMessage{}, false
			}
			if err != nil {
				t.Fatal(err)
			}
			if m.ConversationID == a.Conversation.ID {
				return m, true
			}
		}
	}
	got, ok := claimFor()
	if !ok || got.ID != a.Message.ID {
		t.Fatalf("first claim = %+v, want the older text %s", got, a.Message.ID)
	}
	if again, ok := claimFor(); ok {
		t.Fatalf("claimed %s while %s was in flight", again.ID, got.ID)
	}
	if err := s.SettleInboundMessage(ctx, got.ID, got.LeaseToken, InboundOutcome{Status: RouteRouted, Disposition: "delivered"}, now); err != nil {
		t.Fatal(err)
	}
	next, ok := claimFor()
	if !ok || next.ID != b.Message.ID {
		t.Fatalf("after settle claimed %+v, want %s", next, b.Message.ID)
	}
}

// TestOpenOutboundConversationIsTenantScoped proves a send links its job to
// the same thread an inbound reply lands in, and cannot open a thread on a
// number another tenant holds.
func TestOpenOutboundConversationIsTenantScoped(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	mandateID := seedConversationMandate(t, s, orgID, agentID)
	to := randE164(t)
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)

	conv, err := s.OpenOutboundConversation(ctx, OutboundOpen{
		OrgID: orgID, Mode: "test", MandateID: mandateID, WorkspaceAddress: pn.E164, ContactAddress: to, At: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.RecordInbound(ctx, inboundRecord(pn.E164, to, "yes"))
	if err != nil {
		t.Fatal(err)
	}
	if reply.Conversation.ID != conv.ID {
		t.Errorf("reply landed in %s, want the send's thread %s", reply.Conversation.ID, conv.ID)
	}
	jobs, err := s.ListConversationJobs(ctx, conv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].MandateID != mandateID {
		t.Errorf("jobs = %+v, want the sending job", jobs)
	}

	otherOrg, _ := seedPhoneOrg(t, s)
	if _, err := s.OpenOutboundConversation(ctx, OutboundOpen{
		OrgID: otherOrg, Mode: "test", MandateID: mandateID, WorkspaceAddress: pn.E164, ContactAddress: to, At: at,
	}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant opened a thread on this number: err = %v", err)
	}
}

// seedConversationMandate inserts a working mandate under an existing org and
// agent, the fixture a conversation job link needs.
func seedConversationMandate(t *testing.T, s *Store, orgID, agentID string) string {
	t.Helper()
	ctx := context.Background()
	actorID, revID, mandateID := ids.New("act"), ids.New("agr"), ids.New("mnd")
	if _, err := s.pool.Exec(ctx,
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`,
		actorID, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	// One revision per agent: a second job under the same agent reuses it.
	if _, err := s.pool.Exec(ctx,
		`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')
		 on conflict (agent_id, revision) do nothing`, revID, agentID); err != nil {
		t.Fatalf("seed agent revision: %v", err)
	}
	if err := s.pool.QueryRow(ctx, `select id from agent_revisions where agent_id = $1 and revision = 1`, agentID).Scan(&revID); err != nil {
		t.Fatalf("read agent revision: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		 values ($1,$2,'test',$3,$4,'text the supplier','working',$5)`,
		mandateID, orgID, agentID, revID, actorID); err != nil {
		t.Fatalf("seed mandate: %v", err)
	}
	return mandateID
}

// TestMissingProviderMessageIDs proves the reconciler's lookup returns only
// vendor ids no message holds.
func TestMissingProviderMessageIDs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	rec, err := s.RecordInbound(ctx, inboundRecord(pn.E164, randE164(t), "hi"))
	if err != nil {
		t.Fatal(err)
	}
	lost := ids.New("msg")
	missing, err := s.MissingProviderMessageIDs(ctx, []string{rec.Message.ProviderMessageID, lost})
	if err != nil || len(missing) != 1 || missing[0] != lost {
		t.Errorf("missing = %v (%v), want [%s]", missing, err, lost)
	}
}
