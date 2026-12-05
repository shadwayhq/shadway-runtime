package service

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailout"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type emailClock struct{}

func (emailClock) Now() time.Time { return time.Now() }

func emailsFixture(t *testing.T) (*Emails, *storage.Store, dbtest.Tenant, *secrets.Cipher) {
	t.Helper()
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
	tn := dbtest.SeedTenant(t, dbtest.Pool(t))
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cipher, err := secrets.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	clock := emailClock{}
	svc := NewEmails(EmailsDeps{Store: store, Cipher: cipher, Outbox: mailout.New(nil, store, cipher, clock), Clock: clock})
	svc.lookupTXT = func(context.Context, string) ([]string, error) { return nil, errors.New("no dns in tests") }
	return svc, store, tn, cipher
}

// TestEditAndStopOnlyWhileWaiting edits and stops a scheduled email through
// the service, and refuses both once it has left.
func TestEditAndStopOnlyWhileWaiting(t *testing.T) {
	ctx := context.Background()
	svc, store, tn, cipher := emailsFixture(t)
	id := ids.New("eml")
	sealed, err := cipher.SealFor(secrets.JobEmailBodyPurpose(tn.OrgID, "test", id), []byte("Hi Greta"))
	if err != nil {
		t.Fatal(err)
	}
	sendAt := time.Now().Add(time.Minute)
	if _, _, err := store.InsertJobEmail(ctx, storage.JobEmail{
		ID: id, OrgID: tn.OrgID, Mode: "test", MandateID: tn.MandateID, TaskID: tn.TaskID,
		Direction: storage.EmailOut, Action: "mailbox.send", IdempotencyKey: "exec:" + tn.TaskID + ":svc",
		SenderKind: storage.EmailSenderMailbox, FromAddress: "alex@acme.com", Recipients: []string{"greta@northwind.com"},
		Subject: "Code", BodyCiphertext: sealed, Status: storage.EmailStatusScheduled, SendAt: &sendAt,
	}); err != nil {
		t.Fatal(err)
	}

	page, err := svc.List(ctx, tn.OrgID, "test", tn.MandateID, 10, "")
	if err != nil || len(page.Emails) != 1 || page.Emails[0].Body != nil {
		t.Fatalf("list = %+v %v, want one email without a body", page, err)
	}
	body := "Hi Greta, please sign by Oct 24."
	d, err := svc.Update(ctx, tn.OrgID, "test", id, tn.ActorID, nil, &body)
	if err != nil || d.Email.Body == nil || *d.Email.Body != body || d.Email.Email.EditedAt == nil {
		t.Fatalf("update = %+v %v", d.Email, err)
	}
	if !strings.Contains(strings.Join(d.Footer, "\n"), "AI assistant") {
		t.Errorf("footer = %q, want the AI line for an outside recipient", d.Footer)
	}
	if _, err := svc.Stop(ctx, tn.OrgID, "test", id, tn.ActorID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ctx, tn.OrgID, "test", id, tn.ActorID, nil, &body); !errors.Is(err, ErrEmailNotWaiting) {
		t.Fatalf("update after stop = %v, want ErrEmailNotWaiting", err)
	}
}

func TestEmailSettingsValidateAndSignatures(t *testing.T) {
	ctx := context.Background()
	svc, _, tn, _ := emailsFixture(t)
	bad := 0
	if _, err := svc.UpdateSettings(ctx, tn.OrgID, "test", tn.ActorID, EmailSettingsChange{Weekdays: &bad}); !errors.Is(err, ErrEmailSettingsInvalid) {
		t.Fatalf("no days = %v, want invalid", err)
	}
	hold := 10
	v, err := svc.UpdateSettings(ctx, tn.OrgID, "test", tn.ActorID, EmailSettingsChange{HoldSeconds: &hold})
	if err != nil || v.Settings.HoldSeconds != 10 {
		t.Fatalf("hold = %+v %v", v.Settings, err)
	}
	sig, err := svc.UpdateSignature(ctx, tn.OrgID, "test", tn.ActorID, "Head of Operations", "+1 (415) 555-0142")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sig.Lines, "|"); !strings.Contains(got, "Head of Operations, Test Org|+1 (415) 555-0142") {
		t.Fatalf("signature lines = %q", got)
	}
	if _, err := svc.Suppress(ctx, tn.OrgID, "test", tn.ActorID, "Tom <TOM@brightline.io>"); err != nil {
		t.Fatal(err)
	}
	list, err := svc.Suppressions(ctx, tn.OrgID, "test")
	if err != nil || len(list) != 1 || list[0].Address != "tom@brightline.io" {
		t.Fatalf("suppressions = %+v %v", list, err)
	}
}
