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
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestSourceCatalogReturnsGrantedInstances proves the catalog lists exactly the
// mandate's granted source instances, in the mandate's order, and that a grant
// whose instance the catalog no longer has is skipped rather than failing the
// load — the router simply cannot route to it.
func TestSourceCatalogReturnsGrantedInstances(t *testing.T) {
	store, orgID := storeWithOrg(t)
	ctx := context.Background()

	// Two real instances the mandate grants, plus a third granted id with no
	// backing instance row to prove the skip-missing path.
	gmail := seedInstance(t, store, orgID, "gmail", source.KindGmail)
	web := seedInstance(t, store, orgID, "public_web", source.KindPublicWeb)
	missing := "src_" + ids.New("x")[4:]

	taskID, _ := seedMandateGranting(t, store, orgID, []shadway.SourceGrant{
		{SourceInstanceID: web},
		{SourceInstanceID: missing},
		{SourceInstanceID: gmail},
	})

	got, err := runtimeadapt.NewSourceCatalog(store).Instances(ctx, taskID)
	if err != nil {
		t.Fatalf("Instances: %v", err)
	}
	// Order follows the mandate's Sources, with the missing grant dropped.
	if len(got) != 2 || got[0].ID != web || got[1].ID != gmail {
		t.Fatalf("instances = %v, want [%s %s] in mandate order", ids2(got), web, gmail)
	}
	if got[0].Kind != source.KindPublicWeb || got[1].Kind != source.KindGmail {
		t.Fatalf("kinds = %s/%s, want public_web/gmail", got[0].Kind, got[1].Kind)
	}
}

// TestSourceCatalogEmptyWhenNoGrants proves a mandate that grants no sources
// yields an empty catalog, not an error — the resolver simply never runs.
func TestSourceCatalogEmptyWhenNoGrants(t *testing.T) {
	store, orgID := storeWithOrg(t)
	taskID, _ := seedMandateGranting(t, store, orgID, nil)
	got, err := runtimeadapt.NewSourceCatalog(store).Instances(context.Background(), taskID)
	if err != nil {
		t.Fatalf("Instances: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("instances = %v, want none", ids2(got))
	}
}

func ids2(in []source.Instance) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = s.ID
	}
	return out
}

// storeWithOrg opens the integration store and seeds one tenant with the agent
// rows a mandate needs, returning the store and the org id. It skips when no
// test database is configured.
func storeWithOrg(t *testing.T) (*storage.Store, string) {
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

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	return store, orgID
}

// seedInstance inserts one active source instance under org and returns its id.
// The descriptor is minimal — the catalog round-trips it but this test asserts
// only identity and kind.
func seedInstance(t *testing.T, store *storage.Store, orgID, name string, kind source.Kind) string {
	t.Helper()
	id := "src_" + name + "_" + ids.New("x")[4:]
	err := store.InsertSourceInstance(context.Background(), storage.SourceInstance{
		Mode: "test",
		Instance: source.Instance{
			ID: id, OrgID: orgID, Kind: kind, Status: source.StatusActive,
			Descriptor: source.Descriptor{Kind: kind, Modes: source.Modes{Search: true}},
			CreatedAt:  time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC),
		},
		UpdatedAt: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("insert source instance: %v", err)
	}
	return id
}

// seedMandateGranting seeds an agent and a signed mandate granting the given
// sources, and returns the task id (the mandate id, for run 1) and the signed
// mandate itself so a caller can build an agent.Task without re-verifying it.
func seedMandateGranting(t *testing.T, store *storage.Store, orgID string, grants []shadway.SourceGrant) (string, shadway.Mandate) {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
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

	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	for _, ex := range []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Collector','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Collector','anthropic/claude-x')`, []any{agentRevID, agentID}},
	} {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	mandateID := ids.New("mnd")
	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID,
		Principal: orgID, Subject: "debtor@example.com",
		Capabilities: []string{"email"},
		Sources:      grants,
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	doc, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateMandate(ctx, storage.NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "collect the outstanding invoice", CreatedBy: actorID,
		Authority: []byte(`{"capabilities":["email"]}`), SignedDocument: doc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
			Data:       json.RawMessage(`{"mandate":{"id":"` + mandateID + `"}}`),
			OccurredAt: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC), DedupeKey: "mandate.created:" + mandateID,
		},
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	return mandateID, signed
}
