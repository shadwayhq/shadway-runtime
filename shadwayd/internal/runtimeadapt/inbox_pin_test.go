package runtimeadapt_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestInboxPinIsTheStartersOwn proves a job sends from the inbox of the person
// who started it. A teammate's inbox is connected later, so the old "newest
// active inbox" rule would have picked it; a person with no inbox gets none.
func TestInboxPinIsTheStartersOwn(t *testing.T) {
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
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	key, _ := signer.Generate()
	sig, _ := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Inbox Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	owner, teammate, loner := ids.New("act"), ids.New("act"), ids.New("act")
	agentID, agentRevID := ids.New("agt"), ids.New("agr")
	seed := []struct {
		sql  string
		args []any
	}{
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Sender','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Sender','anthropic/claude-x')`, []any{agentRevID, agentID}},
	}
	for _, actor := range []string{owner, teammate, loner} {
		seed = append(seed,
			struct {
				sql  string
				args []any
			}{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','human','P')`, []any{actor, orgID}},
			struct {
				sql  string
				args []any
			}{`insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk',$1,$2,$3)`, []any{"user_" + actor, orgID, actor}},
		)
	}
	for _, ex := range seed {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	connect := func(actor string) string {
		t.Helper()
		attrs, _ := json.Marshal(map[string]string{"connected_by": "user_" + actor})
		res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
			OrgID: orgID, Mode: "test", ResourceType: "email_inbox", Provider: "mailbox",
			IdempotencyKey: ids.New("idem"), Attributes: attrs,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Settling replaces attributes, as the provisioner's own settle does.
		if _, err := store.SettleManagedResource(ctx, res.ID, orgID, "test", storage.ManagedResourceSettlement{Status: storage.ResourceActive, Attributes: attrs}); err != nil {
			t.Fatal(err)
		}
		return res.ID
	}
	ownerInbox := connect(owner)
	time.Sleep(10 * time.Millisecond) // created_at orders the inboxes
	connect(teammate)

	start := func(createdBy string) string {
		t.Helper()
		mandateID := ids.New("mnd")
		signed, err := shadway.Mandate{
			ID: mandateID, Version: 1, TaskID: mandateID, Principal: orgID, Subject: "inbox",
			Capabilities: []string{"mailbox"},
			Allow:        []shadway.Rule{{ID: "allow-mailbox.send", Action: "mailbox.send"}},
			ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), OnBoundary: shadway.BoundaryPause,
		}.Sign(sig)
		if err != nil {
			t.Fatal(err)
		}
		doc, _ := json.Marshal(signed)
		if err := store.CreateMandate(ctx, storage.NewMandate{
			MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
			Objective: "send the quote", CreatedBy: createdBy,
			Authority: []byte(`{"capabilities":["mailbox"]}`), SignedDocument: doc,
			Created: outbox.Event{
				OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
				Data:       json.RawMessage(`{"mandate":{"id":"` + mandateID + `"}}`),
				OccurredAt: time.Now().UTC(), DedupeKey: "mandate.created:" + mandateID,
			},
		}); err != nil {
			t.Fatalf("CreateMandate: %v", err)
		}
		return mandateID
	}

	st := runtimeadapt.NewStore(store, sig)

	ownersJob := start(owner)
	if _, err := st.LoadTask(ctx, ownersJob); err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	pin, err := store.GetTaskResourcePin(ctx, ownersJob, "mailbox")
	if err != nil {
		t.Fatalf("expected a pin: %v", err)
	}
	if pin.ResourceID != ownerInbox {
		t.Fatalf("pinned %s, want the starter's inbox %s", pin.ResourceID, ownerInbox)
	}

	lonersJob := start(loner)
	task, err := st.LoadTask(ctx, lonersJob)
	if err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	if task.Grants[0].CredentialRef != "" {
		t.Fatal("a person with no inbox was given a teammate's")
	}
	if _, err := store.GetTaskResourcePin(ctx, lonersJob, "mailbox"); err == nil {
		t.Fatal("pinned an inbox for a person who has none")
	}
}
