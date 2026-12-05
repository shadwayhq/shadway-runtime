package app

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type guardClock struct{ t time.Time }

func (c guardClock) Now() time.Time { return c.t }

// guardFixture is one signed mandate in a real database, with the signer that
// signed it and the ids a lifecycle command needs.
type guardFixture struct {
	store     *storage.Store
	sig       *signer.Ed25519Signer
	orgID     string
	actorID   string
	mandateID string
}

func newGuardFixture(t *testing.T) guardFixture {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open seed pool: %v", err)
	}
	t.Cleanup(pool.Close)

	key, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	f := guardFixture{store: store, sig: sig, orgID: ids.New("org"), actorID: ids.New("act"), mandateID: ids.New("mnd")}
	if err := store.CreateOrganization(ctx, f.orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	agentID, agentRevID := ids.New("agt"), ids.New("agr")
	for _, ex := range []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`, []any{f.actorID, f.orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, f.orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
	} {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := store.CreateMandate(ctx, storage.NewMandate{
		MandateID: f.mandateID, OrgID: f.orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "pay the invoice", CreatedBy: f.actorID,
		Authority: []byte(`{"capabilities":["email"]}`), SignedDocument: f.doc(t, true),
		Created: outbox.Event{
			OrgID: f.orgID, Mode: "test", MandateID: f.mandateID, Type: outbox.TypeMandateCreated,
			Data:       json.RawMessage(`{"mandate":{"id":"` + f.mandateID + `"}}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "mandate.created:" + f.mandateID,
		},
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	return f
}

// doc signs the fixture's mandate with the given prohibitions. valid=false
// widens the document after signing, the shape of a tampered row.
func (f guardFixture) doc(t *testing.T, valid bool, prohibitions ...string) []byte {
	t.Helper()
	m, err := shadway.Mandate{
		ID: f.mandateID, Version: 1, TaskID: f.mandateID, Principal: f.orgID, Subject: "vendor",
		Capabilities: []string{"email"},
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		Prohibitions: prohibitions,
		ExpiresAt:    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}.Sign(f.sig)
	if err != nil {
		t.Fatal(err)
	}
	if !valid {
		m.Prohibitions = nil
	}
	doc, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// replace publishes a new configuration version carrying doc.
func (f guardFixture) replace(t *testing.T, expected int32, doc []byte) {
	t.Helper()
	if err := f.store.ReplaceMandateConfiguration(context.Background(), storage.MandateConfigurationWrite{
		MandateID: f.mandateID, OrgID: f.orgID, Mode: "test", ExpectedVersion: expected,
		Guidance: []string{}, SignedDocument: doc, ActorID: f.actorID, Reason: "test amendment",
	}); err != nil {
		t.Fatalf("replace configuration: %v", err)
	}
}

// TestBrowserTaskGuardNeverServesStaleAuthority walks one mandate through the
// changes a cache could get wrong — an amendment, a tampered version, a pause
// and a cancel — and proves each is observed on the very next check, while an
// unchanged mandate is answered without re-verifying.
func TestBrowserTaskGuardNeverServesStaleAuthority(t *testing.T) {
	f := newGuardFixture(t)
	ctx := context.Background()
	clock := guardClock{t: time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)}
	guard := newBrowserTaskGuard(f.store, f.sig, clock)
	authz := operationMandateAuthorizer{inner: guard}
	task := f.mandateID

	a, err := guard.Check(ctx, task)
	if err != nil || !a.Runnable || a.Revoked || len(a.Prohibitions) != 0 {
		t.Fatalf("initial check = %+v, %v; want runnable with no prohibitions", a, err)
	}
	if _, err := guard.Check(ctx, task); err != nil {
		t.Fatal(err)
	}
	if hits, misses := guard.mandates.Stats(); hits != 1 || misses != 1 {
		t.Fatalf("hits, misses = %d, %d; want the second check served from cache", hits, misses)
	}

	// Amend: a new signed version binds on the next check.
	f.replace(t, 1, f.doc(t, true, "wire_money"))
	a, err = guard.Check(ctx, task)
	if err != nil || !a.Runnable || !slices.Equal(a.Prohibitions, []string{"wire_money"}) {
		t.Fatalf("after amend = %+v, %v; want the amended prohibition", a, err)
	}
	m, _, err := authz.Authorize(ctx, task)
	if err != nil || !slices.Equal(m.Prohibitions, []string{"wire_money"}) {
		t.Fatalf("authorize after amend = %v, %v; want the amended prohibition", m.Prohibitions, err)
	}

	// Tamper: a version whose signature does not cover its content revokes and
	// denies, even though the previous version is still cached.
	f.replace(t, 2, f.doc(t, false, "wire_money"))
	if a, err := guard.Check(ctx, task); err != nil || !a.Revoked {
		t.Fatalf("tampered check = %+v, %v; want revoked", a, err)
	}
	if _, _, err := authz.Authorize(ctx, task); err == nil {
		t.Fatal("authorize of a tampered version succeeded, want denial")
	}
	f.replace(t, 3, f.doc(t, true, "wire_money"))

	// Pause: a soft stop on the next check.
	if ok, err := f.store.RequestMandatePause(ctx, storage.MandateCommand{
		MandateID: f.mandateID, OrgID: f.orgID, Mode: "test", ExpectedStatus: "created", At: time.Now(),
	}); err != nil || !ok {
		t.Fatalf("pause = %v, %v", ok, err)
	}
	if a, err := guard.Check(ctx, task); err != nil || a.Runnable || a.Revoked {
		t.Fatalf("paused check = %+v, %v; want not runnable, not revoked", a, err)
	}

	// Cancel: a hard stop on the next check.
	if ok, err := f.store.CancelMandate(ctx, storage.MandateCommand{
		MandateID: f.mandateID, OrgID: f.orgID, Mode: "test", ExpectedStatus: "created", At: time.Now(),
		Event: outbox.Event{
			OrgID: f.orgID, Mode: "test", MandateID: f.mandateID, Type: outbox.TypeMandateStatusChanged,
			Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(),
		},
	}); err != nil || !ok {
		t.Fatalf("cancel = %v, %v", ok, err)
	}
	if a, err := guard.Check(ctx, task); err != nil || !a.Revoked {
		t.Fatalf("canceled check = %+v, %v; want revoked", a, err)
	}
}

// TestBrowserTaskGuardExpiryIsNotCached proves expiry is judged against the
// clock on every check, not frozen into the cached entry.
func TestBrowserTaskGuardExpiryIsNotCached(t *testing.T) {
	f := newGuardFixture(t)
	ctx := context.Background()
	guard := newBrowserTaskGuard(f.store, f.sig, guardClock{t: time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)})
	if a, err := guard.Check(ctx, f.mandateID); err != nil || !a.Runnable {
		t.Fatalf("before expiry = %+v, %v; want runnable", a, err)
	}
	guard.clock = guardClock{t: time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)}
	if a, err := guard.Check(ctx, f.mandateID); err != nil || !a.Revoked {
		t.Fatalf("after expiry = %+v, %v; want revoked", a, err)
	}
}

// TestBrowserTaskGuardConcurrentChecks runs many checks at once against one
// mandate while it is amended; under -race it proves the shared cache is safe
// and that every answer is one of the two signed versions.
func TestBrowserTaskGuardConcurrentChecks(t *testing.T) {
	f := newGuardFixture(t)
	ctx := context.Background()
	guard := newBrowserTaskGuard(f.store, f.sig, guardClock{t: time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)})

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		bad  []string
		stop = make(chan struct{})
	)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				a, err := guard.Check(ctx, f.mandateID)
				ok := err == nil && a.Runnable &&
					(len(a.Prohibitions) == 0 || slices.Equal(a.Prohibitions, []string{"wire_money"}))
				if !ok {
					mu.Lock()
					bad = append(bad, "unexpected authority")
					mu.Unlock()
				}
			}
		}()
	}
	f.replace(t, 1, f.doc(t, true, "wire_money"))
	close(stop)
	wg.Wait()
	if len(bad) > 0 {
		t.Fatalf("%d checks returned an authority that was never signed", len(bad))
	}
	a, err := guard.Check(ctx, f.mandateID)
	if err != nil || !slices.Equal(a.Prohibitions, []string{"wire_money"}) {
		t.Fatalf("after amend = %+v, %v; want the amended version", a, err)
	}
}
