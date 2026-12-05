package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// newMailboxClaim builds a send-record fixture bound to a seeded task. A reply
// knows its thread at claim; this fixture models a fresh send whose thread is
// still unknown, so ThreadID is filled only on promotion.
func newMailboxClaim(orgID, taskID, key string) NewMailboxMessage {
	return NewMailboxMessage{
		IdempotencyKey: key, OrgID: orgID, Mode: "test", TaskID: taskID,
		Ref: "gmail|user|conn", Action: "mailbox.send",
		Recipients: []string{"to@example.com"}, Subject: "hello",
		AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
}

// TestClaimMailboxMessageIsInsertOnce proves the two-phase claim: a replayed
// claim with the same key returns the ORIGINAL record untouched, so a retried
// send reconstructs the same intent instead of dispatching a second message.
func TestClaimMailboxMessageIsInsertOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	key := "exec:" + taskID + ":0:0"

	first, inserted, err := s.ClaimMailboxMessage(ctx, newMailboxClaim(orgID, taskID, key))
	if err != nil {
		t.Fatal(err)
	}
	if !inserted {
		t.Fatal("first claim did not insert")
	}
	if first.Status != MailboxAttempting {
		t.Fatalf("status = %q, want attempting", first.Status)
	}

	drifted := newMailboxClaim(orgID, taskID, key)
	drifted.Subject = "tampered"
	replay, inserted, err := s.ClaimMailboxMessage(ctx, drifted)
	if err != nil {
		t.Fatal(err)
	}
	if inserted {
		t.Fatal("replay must not insert a second record")
	}
	if replay.Subject != "hello" {
		t.Fatalf("replay overwrote the original subject: %q", replay.Subject)
	}
}

// TestPromoteMailboxMessage proves promotion sets the receipt (message and thread
// ids) and status while the recipients and subject captured at claim are
// untouched, and that the record then reads back with the receipt.
func TestPromoteMailboxMessage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	key := "exec:" + taskID + ":0:1"

	if _, _, err := s.ClaimMailboxMessage(ctx, newMailboxClaim(orgID, taskID, key)); err != nil {
		t.Fatal(err)
	}
	promoted, err := s.PutMailboxMessage(ctx, key, MailboxMessagePromotion{
		Status: MailboxSent, MessageID: "msg-1", ThreadID: "thr-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Status != MailboxSent || promoted.Subject != "hello" {
		t.Fatalf("promotion altered canonical fields: %+v", promoted)
	}
	if promoted.MessageID != "msg-1" || promoted.ThreadID != "thr-1" {
		t.Fatalf("receipt not persisted: %+v", promoted)
	}

	got, err := s.GetMailboxMessage(ctx, key)
	if err != nil || got.ThreadID != "thr-1" {
		t.Fatalf("read back = %+v err %v", got, err)
	}
}

// TestGetMailboxMessageMissing proves an unknown key is ErrNotFound — the normal
// pre-send state the channel treats as "not yet claimed".
func TestGetMailboxMessageMissing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.GetMailboxMessage(ctx, "exec:absent:0:0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key = %v, want ErrNotFound", err)
	}
}
