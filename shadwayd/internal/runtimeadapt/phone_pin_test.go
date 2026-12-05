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

// TestAgentScopedPhonePin proves the per-agent persistence path: a phone number
// assigned to an agent is resolved for a task of that agent, its credential ref
// is populated, and the resolution is snapshotted into the task pin so a later
// reassignment cannot change a running mandate's number.
func TestAgentScopedPhonePin(t *testing.T) {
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
	if err := store.CreateOrganization(ctx, orgID, "Phone Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	actorID, agentID, agentRevID := ids.New("act"), ids.New("agt"), ids.New("agr")
	for _, ex := range []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Caller','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Caller','anthropic/claude-x')`, []any{agentRevID, agentID}},
	} {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// A provisioned, active phone number resource assigned to the agent.
	res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SettleManagedResource(ctx, res.ID, orgID, "test", storage.ManagedResourceSettlement{Status: storage.ResourceActive}); err != nil {
		t.Fatal(err)
	}
	pn, err := store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{
		OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: "+1302" + ids.New("n")[:7], AssignmentStatus: storage.PhoneAvailable,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.TransitionPhoneNumber(ctx, storage.PhoneNumberTransition{
		ID: pn.ID, OrgID: orgID, Mode: "test", From: storage.PhoneAvailable, To: storage.PhoneAssigned, AssignedAgentID: agentID,
	}); err != nil {
		t.Fatal(err)
	}

	// A signed mandate with the phone capability.
	mandateID := ids.New("mnd")
	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID, Principal: orgID, Subject: "+14155550100",
		Capabilities: []string{"phone"},
		Allow:        []shadway.Rule{{ID: "allow-phone.call", Action: "phone.call"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), OnBoundary: shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := json.Marshal(signed)
	if err := store.CreateMandate(ctx, storage.NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "confirm the delivery date", CreatedBy: actorID,
		Authority: []byte(`{"capabilities":["phone"]}`), SignedDocument: doc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
			Data:       json.RawMessage(`{"mandate":{"id":"` + mandateID + `"}}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "mandate.created:" + mandateID,
		},
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}

	st := runtimeadapt.NewStore(store, sig)
	task, err := st.LoadTask(ctx, mandateID)
	if err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	if len(task.Grants) != 1 || task.Grants[0].Capability != "phone" {
		t.Fatalf("grants = %+v, want one phone grant", task.Grants)
	}
	if task.Grants[0].CredentialRef == "" {
		t.Fatal("phone grant has no credential ref; the agent's assigned number should resolve")
	}

	// The resolution snapshotted the resource into the task pin, so a running
	// mandate keeps this exact number even if the agent is later reassigned.
	gotPin, err := store.GetTaskResourcePin(ctx, mandateID, "phone")
	if err != nil {
		t.Fatalf("expected a task pin snapshot: %v", err)
	}
	if gotPin.ResourceID != res.ID {
		t.Fatalf("pinned resource = %s, want the agent's number %s", gotPin.ResourceID, res.ID)
	}

	// A job whose agent holds no number calls from the workspace's default.
	if _, err := store.SetDefaultPhoneNumber(ctx, pn.ID, orgID, "test"); err != nil {
		t.Fatal(err)
	}
	jobAgent, jobRev := ids.New("agt"), ids.New("agr")
	for _, ex := range []struct {
		sql  string
		args []any
	}{
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Job','anthropic/claude-x')`, []any{jobAgent, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Job','anthropic/claude-x')`, []any{jobRev, jobAgent}},
	} {
		if _, err := pool.Exec(ctx, ex.sql, ex.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	jobID := ids.New("mnd")
	jobSigned, err := shadway.Mandate{
		ID: jobID, Version: 1, TaskID: jobID, Principal: orgID, Subject: "+14155550100",
		Capabilities: []string{"phone"},
		Allow:        []shadway.Rule{{ID: "allow-phone.call", Action: "phone.call"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), OnBoundary: shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatal(err)
	}
	jobDoc, _ := json.Marshal(jobSigned)
	if err := store.CreateMandate(ctx, storage.NewMandate{
		MandateID: jobID, OrgID: orgID, Mode: "test", AgentID: jobAgent, AgentRevisionID: jobRev,
		Objective: "test call", CreatedBy: actorID,
		Authority: []byte(`{"capabilities":["phone"]}`), SignedDocument: jobDoc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: jobID, Type: outbox.TypeMandateCreated,
			Data:       json.RawMessage(`{"mandate":{"id":"` + jobID + `"}}`),
			OccurredAt: time.Now().UTC(), DedupeKey: "mandate.created:" + jobID,
		},
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}
	if _, err := st.LoadTask(ctx, jobID); err != nil {
		t.Fatalf("LoadTask: %v", err)
	}
	jobPin, err := store.GetTaskResourcePin(ctx, jobID, "phone")
	if err != nil || jobPin.ResourceID != res.ID {
		t.Fatalf("job pin = %+v, %v; want the default number %s", jobPin, err, res.ID)
	}
}
