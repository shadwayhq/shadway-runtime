package dbtest

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// Tenant is the fixture chain a mandate-scoped row hangs off.
type Tenant struct {
	OrgID     string
	ActorID   string
	AgentID   string
	MandateID string
	// TaskID is the mandate's first run; the runtime uses the mandate id.
	TaskID string
}

// Pool opens a pool on the configured test database, or skips the test when
// none is configured.
func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(EnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("dbtest: open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// SeedTenant inserts an organization, actor, agent, agent revision, mandate,
// authority version, and task in test mode with fresh random ids. Every test
// that needs a mandate-scoped fixture uses this instead of its own copy.
func SeedTenant(t *testing.T, pool *pgxpool.Pool) Tenant {
	t.Helper()
	ctx := context.Background()
	tn := Tenant{
		OrgID: ids.New("org"), ActorID: ids.New("act"), AgentID: ids.New("agt"), MandateID: ids.New("mnd"),
	}
	tn.TaskID = tn.MandateID
	agentRevID := ids.New("agr")
	steps := []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version) values ($1, 'Test Org', '2026-08-12')`, []any{tn.OrgID}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1, $2, 'test', 'machine', 'Test')`, []any{tn.ActorID, tn.OrgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1, $2, 'test', 'A', 'anthropic/claude-x')`, []any{tn.AgentID, tn.OrgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1, $2, 1, 'A', 'anthropic/claude-x')`, []any{agentRevID, tn.AgentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1, $2, 'test', $3, $4, 'do a thing', 'working', $5)`, []any{tn.MandateID, tn.OrgID, tn.AgentID, agentRevID, tn.ActorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1, 1, $2, 'test', '{}', '{}', $3)`, []any{tn.MandateID, tn.OrgID, tn.ActorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1, $1, $2, 'test', 1, 'running')`, []any{tn.TaskID, tn.OrgID}},
	}
	for _, st := range steps {
		if _, err := pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("dbtest: seed tenant: %v", err)
		}
	}
	return tn
}
