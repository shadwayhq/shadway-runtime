package runtimeadapt

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestReplyAudienceIsTheConversationContact proves a conversation reply is
// resolved to the contact it reaches, so the gateway's flow checks and
// inference taint treat it as external. A conversation outside the task's
// tenant still yields a non-empty audience.
func TestReplyAudienceIsTheConversationContact(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	orgID, actorID, agentID, revID, mandateID := ids.New("org"), ids.New("act"), ids.New("agt"), ids.New("agr"), ids.New("mnd")
	if err := store.CreateOrganization(ctx, orgID, "Acme", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','T')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{revID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'answer texts','working',$5)`, []any{mandateID, orgID, agentID, revID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, state, runtime_status) values ($1,$1,$2,'test',1,'{}','running')`, []any{mandateID, orgID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs := fmt.Sprintf("+1415%07d", rand.IntN(10_000_000)), fmt.Sprintf("+1628%07d", rand.IntN(10_000_000))
	if _, err := store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: ours, AssignmentStatus: storage.PhoneAvailable}); err != nil {
		t.Fatal(err)
	}
	rec, err := store.RecordInbound(ctx, storage.InboundRecord{
		ProviderMessageID: ids.New("msg"), WorkspaceAddress: ours, ContactAddress: theirs, Body: "hi",
		OccurredAt: time.Now().UTC(), RouteAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}

	r := NewActionResolver(store, nil)
	got, err := r.conversationAudience(ctx, mandateID, map[string]any{"conversation_id": rec.Conversation.ID})
	if err != nil || len(got) != 1 || got[0] != theirs {
		t.Errorf("audience = %v (%v), want [%s]", got, err, theirs)
	}
	got, err = r.conversationAudience(ctx, mandateID, map[string]any{"conversation_id": "cnv_elsewhere"})
	if err != nil || len(got) != 1 {
		t.Errorf("unknown conversation audience = %v (%v), want a non-empty external audience", got, err)
	}
}
