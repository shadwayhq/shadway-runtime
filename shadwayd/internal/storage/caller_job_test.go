package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// A callback goes to the job that called the person only when exactly one open
// job did. With two, picking the newest would hand one job's caller to the
// other, so the call is taken without a job instead.
func TestOpenJobForCallerRefusesToGuess(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, first := seedMandate(t, s)
	seedTask(t, s, orgID, first, first, 1)
	person := randE164(t)
	now := time.Date(2026, 10, 8, 15, 0, 0, 0, time.UTC)

	place := func(mandateID string, at time.Time) {
		t.Helper()
		call, _, _, err := s.ClaimPhoneCallWithOperation(ctx, NewPhoneCall{
			OperationID: "exec:" + mandateID + ":0:" + ids.New("c"), OrgID: orgID, Mode: "test", TaskID: mandateID,
			Action: "phone.call", FromNumber: "+14155550142", ToNumber: person, Objective: "Call " + mandateID,
		}, mandateID, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveCall(ctx, CallObservation{
			ProviderCallID: "call_" + ids.New("x"), OperationID: call.OperationID, Status: CallOngoing, StartedAt: &at,
		}, at); err != nil {
			t.Fatal(err)
		}
	}

	place(first, now)
	got, err := s.OpenJobForCaller(ctx, orgID, "test", person)
	if err != nil || got.MandateID != first {
		t.Fatalf("one open job: got %+v err=%v, want %s", got, err, first)
	}

	second := ids.New("mnd")
	if _, err := s.pool.Exec(ctx,
		`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		 select $1, org_id, mode, agent_id, agent_revision_id, 'a second thing', status, created_by from mandates where id = $2`,
		second, first); err != nil {
		t.Fatal(err)
	}
	seedTask(t, s, orgID, second, second, 1)
	place(second, now.Add(time.Hour))
	// The first job calls again: two calls from one job are still one job.
	place(first, now.Add(2*time.Hour))

	got, err = s.OpenJobForCaller(ctx, orgID, "test", person)
	if !errors.Is(err, ErrNotFound) || got.MandateID != "" {
		t.Fatalf("two open jobs: got %+v err=%v, want no job", got, err)
	}

	if _, err := s.pool.Exec(ctx, `update mandates set status = 'completed' where id = $1`, second); err != nil {
		t.Fatal(err)
	}
	got, err = s.OpenJobForCaller(ctx, orgID, "test", person)
	if err != nil || got.MandateID != first {
		t.Fatalf("one job left open: got %+v err=%v, want %s", got, err, first)
	}
}

// The same rule holds for jobs texting the person: a callback goes to the one
// open job reaching them, by call or by text, and to no job when there are two.
func TestOpenJobForCallerCountsTextingJobs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, agentID := seedPhoneOrg(t, s)
	pn := seedPhoneNumber(t, s, orgID)
	person := randE164(t)
	rec, err := s.RecordInbound(ctx, inboundRecord(pn.E164, person, "hi"))
	if err != nil {
		t.Fatal(err)
	}
	mode := rec.Conversation.Mode
	at := time.Date(2026, 10, 8, 15, 0, 0, 0, time.UTC)

	first := seedConversationMandate(t, s, orgID, agentID)
	if err := s.LinkConversationJob(ctx, rec.Conversation, first, "participant", at); err != nil {
		t.Fatal(err)
	}
	got, err := s.OpenJobForCaller(ctx, orgID, mode, person)
	if err != nil || got.MandateID != first {
		t.Fatalf("one texting job: got %+v err=%v, want %s", got, err, first)
	}

	second := seedConversationMandate(t, s, orgID, agentID)
	if err := s.LinkConversationJob(ctx, rec.Conversation, second, "participant", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err = s.OpenJobForCaller(ctx, orgID, mode, person)
	if !errors.Is(err, ErrNotFound) || got.MandateID != "" {
		t.Fatalf("two texting jobs: got %+v err=%v, want no job", got, err)
	}
}
