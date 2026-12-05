package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// newEmailClaim builds a canonical send-record fixture bound to a seeded task.
func newEmailClaim(orgID, taskID, key string) NewEmailMessage {
	return NewEmailMessage{
		IdempotencyKey: key, OrgID: orgID, Mode: "test", TaskID: taskID,
		Ref: "email:1|from|Name|dom", Action: "email.send",
		FromAddress: "agent@mail.example.com", FromName: "Agent",
		Recipients: []string{"to@example.com"}, CC: []string{}, BCC: []string{},
		ReplyTo: "", Subject: "hello", RequestHash: "hash-1",
		BodyCiphertext: []byte("sealed-bytes"), BodyHTML: false,
		AttemptedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
}

// TestClaimEmailMessageIsInsertOnce proves the two-phase claim: a replayed claim
// with the same key returns the ORIGINAL record untouched, so a retried send
// reconstructs the same intent instead of dispatching a second email.
func TestClaimEmailMessageIsInsertOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	key := "exec:" + taskID + ":0:0"

	first, inserted, err := s.ClaimEmailMessage(ctx, newEmailClaim(orgID, taskID, key))
	if err != nil {
		t.Fatal(err)
	}
	if !inserted {
		t.Fatal("first claim did not insert")
	}
	if first.Status != EmailAttempting {
		t.Fatalf("status = %q, want attempting", first.Status)
	}
	if string(first.BodyCiphertext) != "sealed-bytes" {
		t.Fatalf("body not persisted: %q", first.BodyCiphertext)
	}

	// A replay whose payload drifted must still find the original row — the store
	// preserves it; the provider's hash guard is what rejects the drift.
	drifted := newEmailClaim(orgID, taskID, key)
	drifted.Subject = "tampered"
	replay, inserted, err := s.ClaimEmailMessage(ctx, drifted)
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

// TestPromoteAndResolveEmailMessage proves promotion sets the provider id and RFC
// id and that both lookups then resolve, while the canonical request is untouched.
func TestPromoteAndResolveEmailMessage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	key := "exec:" + taskID + ":0:1"

	// Unique partial indexes on provider and RFC ids mean fixed values would
	// collide with a prior run; mint fresh ones.
	providerID := ids.New("re")
	rfcID := ids.New("rfc") + "@mail.example.com"
	if _, _, err := s.ClaimEmailMessage(ctx, newEmailClaim(orgID, taskID, key)); err != nil {
		t.Fatal(err)
	}
	promoted, err := s.PutEmailMessage(ctx, key, EmailMessagePromotion{
		Status: EmailSent, ProviderMessageID: providerID, RFCMessageID: rfcID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Status != EmailSent || promoted.Subject != "hello" {
		t.Fatalf("promotion altered canonical fields: %+v", promoted)
	}

	byProvider, err := s.GetEmailMessageByProviderID(ctx, providerID)
	if err != nil || byProvider.IdempotencyKey != key {
		t.Fatalf("provider lookup = %+v err %v", byProvider, err)
	}
	byRFC, err := s.GetEmailMessageByRFCMessageID(ctx, rfcID)
	if err != nil || byRFC.IdempotencyKey != key {
		t.Fatalf("rfc lookup = %+v err %v", byRFC, err)
	}
}

// TestEmailMessageLookupsMissing proves an unknown or empty provider/RFC id is
// ErrNotFound, never a spurious match on a not-yet-enriched record.
func TestEmailMessageLookupsMissing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	// A claimed-but-unpromoted record has empty provider and RFC ids.
	if _, _, err := s.ClaimEmailMessage(ctx, newEmailClaim(orgID, taskID, "exec:"+taskID+":0:2")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetEmailMessageByProviderID(ctx, "re_absent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown provider id = %v, want ErrNotFound", err)
	}
	if _, err := s.GetEmailMessageByRFCMessageID(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty rfc id must not match an unenriched record, got %v", err)
	}
}
