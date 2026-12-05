package discovery

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeMailboxes struct{ boxes map[string]Reader }

func (f fakeMailboxes) Mine(context.Context, string, string, string) (*OwnMailbox, error) {
	return nil, nil
}

func (f fakeMailboxes) OpenMail(_ context.Context, _, _, _, id string) (Reader, error) {
	if m, ok := f.boxes[id]; ok {
		return m, nil
	}
	return nil, ErrMailboxNotReady
}

func newTestService(t *testing.T, boxes map[string]Reader) (*Service, Person) {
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
	org := ids.New("org")
	pool := dbtest.Pool(t)
	if _, err := pool.Exec(ctx, `insert into organizations (id, name, default_api_version) values ($1, 'Acme', '2026-08-12')`, org); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Deps{Store: store, Mailboxes: fakeMailboxes{boxes: boxes}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return fixtureNow }})
	if err != nil {
		t.Fatal(err)
	}
	return svc, Person{OrgID: org, Mode: "live", UserID: "user_" + ids.New("u")}
}

// waitDone runs the background runner until the person's run settles.
func waitDone(t *testing.T, svc *Service, who Person) View {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		v, err := svc.Get(context.Background(), who)
		if err != nil {
			t.Fatal(err)
		}
		if v.State == StateDone || v.State == StateFailed {
			return v
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("discovery did not settle")
	return View{}
}

func TestServiceRunsWithoutMailAndThenWithIt(t *testing.T) {
	svc, who := newTestService(t, map[string]Reader{"mr_gmail": recruiterMailbox()})
	svc.StartRunner()
	t.Cleanup(svc.Stop)
	ctx := context.Background()

	v, err := svc.Get(ctx, who)
	if err != nil || v.State != StateNone {
		t.Fatalf("before start: %+v, %v", v, err)
	}
	if _, err := svc.Start(ctx, who, StartInput{Email: "alex@acme.com", DisplayName: "Alex Rivera"}); err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, svc, who)
	if v.State != StateDone || len(v.Ready) != 4 || len(v.Found) != 0 || v.Profile.PersonalEmail || v.Profile.Website != "acme.com" {
		t.Fatalf("after sign-in: %+v", v)
	}

	// Starting again with nothing new is a no-op that returns the run.
	again, err := svc.Start(ctx, who, StartInput{Email: "alex@acme.com"})
	if err != nil || again.State != StateDone {
		t.Fatalf("idempotent start: %+v, %v", again, err)
	}

	if _, err := svc.Start(ctx, who, StartInput{MailboxID: "mr_gmail"}); err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, svc, who)
	if v.Counts.Emails == 0 || v.Counts.Threads == 0 || v.Counts.MailboxRead != "mr_gmail" || v.MailboxID != "mr_gmail" {
		t.Fatalf("after gmail: %+v", v.Counts)
	}
	if len(v.Ready) != 4 {
		t.Fatalf("ready jobs lost on the mail restart: %+v", v.Ready)
	}
	if len(v.Profile.People) == 0 || v.Profile.People[0] == "" {
		t.Fatalf("people to mention missing: %+v", v.Profile.People)
	}

	if err := svc.Dismiss(ctx, who, v.Ready[0].ID); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.Get(ctx, who)
	if len(after.Ready) != 3 {
		t.Fatalf("dismissed job still shown: %+v", after.Ready)
	}
}

func TestServiceRejectsUnknownMailbox(t *testing.T) {
	svc, who := newTestService(t, nil)
	if _, err := svc.Start(context.Background(), who, StartInput{Email: "a@acme.com", MailboxID: "mr_nope"}); err != ErrMailboxNotReady {
		t.Fatalf("err = %v, want ErrMailboxNotReady", err)
	}
}

func TestServicePersonalAddressAsksWhereTheyWork(t *testing.T) {
	svc, who := newTestService(t, nil)
	svc.StartRunner()
	t.Cleanup(svc.Stop)
	ctx := context.Background()
	if _, err := svc.Start(ctx, who, StartInput{Email: "alex.rivera@gmail.com", DisplayName: "Alex Rivera"}); err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, svc, who)
	if !v.Profile.PersonalEmail || !v.Profile.NeedsWork || v.Profile.Website != "" {
		t.Fatalf("profile = %+v, want a personal address that asks", v.Profile)
	}
	if _, err := svc.Start(ctx, who, StartInput{WorksForSelf: true}); err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, svc, who)
	if v.Profile.NeedsWork || !v.Profile.WorksForSelf {
		t.Fatalf("after answering: %+v", v.Profile)
	}
}

func TestStaleRunnerCannotOverwriteRestart(t *testing.T) {
	svc, who := newTestService(t, nil)
	ctx := context.Background()
	if _, err := svc.Start(ctx, who, StartInput{Email: "a@acme.com"}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := svc.store.ClaimDiscovery(ctx, "old-runner", time.Minute, maxAttempts)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	hint := "Acme"
	if _, err := svc.Start(ctx, who, StartInput{WorkHint: &hint}); err != nil {
		t.Fatal(err)
	}
	done := string(StateDone)
	err = svc.store.SaveDiscovery(ctx, claimed.ID, "old-runner", claimed.Generation, storage.DiscoveryPatch{State: &done, Finished: true})
	if err != storage.ErrDiscoveryStale {
		t.Fatalf("stale save err = %v, want ErrDiscoveryStale", err)
	}
}
