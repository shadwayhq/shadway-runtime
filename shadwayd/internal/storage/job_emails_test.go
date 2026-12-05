package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func newJobEmail(orgID, mandateID, taskID, key string, sendAt time.Time) JobEmail {
	return JobEmail{
		ID: ids.New("eml"), OrgID: orgID, Mode: "test", MandateID: mandateID, TaskID: taskID,
		Direction: EmailOut, Action: "mailbox.send", IdempotencyKey: key, SenderKind: EmailSenderMailbox,
		FromAddress: "Alex@acme.com", Recipients: []string{"greta@northwind.com"},
		Subject: "New supplier code", BodyCiphertext: []byte("sealed"), Status: EmailStatusScheduled,
		SendAt: &sendAt,
	}
}

// TestJobEmailLifecycle walks one email from scheduled to delivered and proves
// each step's guard: a replay finds the same email, a stopped email cannot be
// claimed, and delivery never overwrites a reply.
func TestJobEmailLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	now := time.Now().UTC().Truncate(time.Microsecond)

	first, inserted, err := s.InsertJobEmail(ctx, newJobEmail(orgID, mandateID, taskID, "exec:"+taskID+":1", now))
	if err != nil || !inserted {
		t.Fatalf("insert: inserted=%v err=%v", inserted, err)
	}
	replay, inserted, err := s.InsertJobEmail(ctx, newJobEmail(orgID, mandateID, taskID, "exec:"+taskID+":1", now))
	if err != nil || inserted || replay.ID != first.ID {
		t.Fatalf("replay: id=%s inserted=%v err=%v, want %s", replay.ID, inserted, err, first.ID)
	}

	edited, err := s.EditJobEmail(ctx, orgID, "test", first.ID, "Edited", []byte("sealed2"), "")
	if err != nil || edited.Subject != "Edited" {
		t.Fatalf("edit: %+v %v", edited, err)
	}
	if _, err := s.ClaimJobEmailSend(ctx, first.ID); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.EditJobEmail(ctx, orgID, "test", first.ID, "Late", nil, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("edit while sending = %v, want ErrNotFound", err)
	}
	sent, err := s.MarkJobEmailSent(ctx, first.ID, JobEmailSend{
		MessageID: "m1", ThreadID: "t1", FromAddress: "alex@acme.com", At: now,
	})
	if err != nil || sent.Status != EmailStatusSent || sent.ThreadID != "t1" {
		t.Fatalf("sent: %+v %v", sent, err)
	}
	if _, err := s.AdvanceJobEmailStatus(ctx, first.ID, EmailStatusReplied, now, ""); err != nil {
		t.Fatalf("replied: %v", err)
	}
	if _, err := s.AdvanceJobEmailStatus(ctx, first.ID, EmailStatusDelivered, now, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delivered after reply = %v, want ErrNotFound", err)
	}
	onThread, err := s.LatestOutboundOnThread(ctx, orgID, "test", "t1")
	if err != nil || onThread.ID != first.ID {
		t.Fatalf("on thread: %+v %v", onThread, err)
	}

	var events int
	if err := s.pool.QueryRow(ctx, `select count(*) from events where mandate_id = $1 and type = 'email.updated'`,
		mandateID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 5 {
		t.Fatalf("email events = %d, want 5 (scheduled, edited, sending, sent, replied)", events)
	}

	second, _, err := s.InsertJobEmail(ctx, newJobEmail(orgID, mandateID, taskID, "exec:"+taskID+":2", now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StopJobEmail(ctx, orgID, "test", second.ID, ""); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := s.ClaimJobEmailSend(ctx, second.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim stopped = %v, want ErrNotFound", err)
	}
}

// TestJobEmailPacingAndBatches checks what the send layer reads to place an
// email: the address's latest slot, today's count, and the batch a same-
// subject email joins.
func TestJobEmailPacingAndBatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	now := time.Now().UTC().Truncate(time.Microsecond)

	if b, err := s.OpenBatchFor(ctx, orgID, "test", taskID, "New supplier code", now.Add(-time.Hour)); err != nil || b != "" {
		t.Fatalf("batch before any email = %q %v", b, err)
	}
	first, _, err := s.InsertJobEmail(ctx, newJobEmail(orgID, mandateID, taskID, "exec:"+taskID+":k1", now))
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.OpenBatchFor(ctx, orgID, "test", taskID, "New supplier code", now.Add(-time.Hour))
	if err != nil || batch != first.ID {
		t.Fatalf("batch = %q %v, want %s", batch, err, first.ID)
	}
	e := newJobEmail(orgID, mandateID, taskID, "exec:"+taskID+":k2", now.Add(5*time.Second))
	e.BatchID = batch
	if _, _, err := s.InsertJobEmail(ctx, e); err != nil {
		t.Fatal(err)
	}
	members, err := s.ListBatchEmails(ctx, orgID, "test", batch)
	if err != nil || len(members) != 2 {
		t.Fatalf("batch members = %d %v, want 2", len(members), err)
	}

	latest, err := s.LatestSendAt(ctx, orgID, "test", "alex@ACME.com")
	if err != nil || !latest.Equal(now.Add(5*time.Second)) {
		t.Fatalf("latest = %v %v", latest, err)
	}
	n, err := s.CountSendsBetween(ctx, orgID, "test", "alex@acme.com", now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("count = %d %v, want 2", n, err)
	}
	stopped, err := s.StopBatchEmails(ctx, orgID, "test", batch, "")
	if err != nil || len(stopped) != 2 {
		t.Fatalf("stop batch = %d %v, want 2", len(stopped), err)
	}
}

func TestEmailSuppressionsAndSettings(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedMandate(t, s)

	got, err := s.GetEmailSettings(ctx, orgID, "test")
	if err != nil || got.HoldSeconds != 30 || got.DailyLimit != 1500 {
		t.Fatalf("defaults = %+v %v", got, err)
	}
	put := DefaultEmailSettings
	put.HoldSeconds = 10
	if got, err = s.PutEmailSettings(ctx, orgID, "test", "", put); err != nil || got.HoldSeconds != 10 {
		t.Fatalf("put = %+v %v", got, err)
	}

	if _, err := s.AddEmailSuppression(ctx, orgID, "test", EmailSuppression{Address: "a@x.com", Reason: SuppressAsked}); err != nil {
		t.Fatal(err)
	}
	hit, err := s.SuppressedAmong(ctx, orgID, "test", []string{"a@x.com", "b@x.com"})
	if err != nil || len(hit) != 1 || hit[0] != "a@x.com" {
		t.Fatalf("suppressed = %v %v", hit, err)
	}
	if err := s.RemoveEmailSuppression(ctx, orgID, "test", "a@x.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveEmailSuppression(ctx, orgID, "test", "a@x.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove = %v, want ErrNotFound", err)
	}
}
