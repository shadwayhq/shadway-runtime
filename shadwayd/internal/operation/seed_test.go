package operation

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// realClock is the operation tests' clock. Lease expiry in the tests is driven by
// explicit now values passed to the store, not by this clock, so a wall clock is
// enough.
type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// testStore opens a store against the configured test database, skipping when
// none is set.
func testStore(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv(storageEnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	s, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

const storageEnvDatabaseURL = "SHADWAYD_TEST_DATABASE_URL"

// seedFixture inserts the org, actor, agent, agent revision, mandate, and task a
// full operation needs, and returns their ids. It seeds with a raw connection so
// the operation package's tests do not depend on the storage package's unexported
// test helpers.
func seedFixture(t *testing.T, s *storage.Store) (orgID, mandateID, taskID string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv(storageEnvDatabaseURL))
	if err != nil {
		t.Fatalf("seed connect: %v", err)
	}
	defer conn.Close(ctx)

	orgID = ids.New("org")
	actorID := ids.New("act")
	agentID := ids.New("agt")
	agentRevID := ids.New("agr")
	mandateID = ids.New("mnd")
	taskID = mandateID
	// Runners lease any open loop operation in the shared database, from any
	// org and of any kind, so one this test leaves open would be adopted by
	// another test's runner (this package's or another's, run in parallel).
	// Cleanups run last first, so this runs after the test's runner stopped.
	t.Cleanup(func() {
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, os.Getenv(storageEnvDatabaseURL))
		if err != nil {
			t.Errorf("close the test's open operations: %v", err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, `update operations
			set status = 'canceled', lease_token = '', lease_expires_at = null, finished_at = coalesce(finished_at, now())
			where org_id = $1 and status not in ('completed', 'failed', 'canceled', 'indeterminate')`, orgID); err != nil {
			t.Errorf("close the test's open operations: %v", err)
		}
	})

	stmts := []struct {
		sql  string
		args []any
	}{
		{`insert into organizations (id, name, default_api_version, metadata) values ($1,$2,'2026-08-12','{}')`, []any{orgID, "Test Org"}},
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`, []any{actorID, orgID}},
		{`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`, []any{agentID, orgID}},
		{`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`, []any{agentRevID, agentID}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		  values ($1,$2,'test',$3,$4,'do a thing','working',$5)`, []any{mandateID, orgID, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
		  values ($1,1,$2,'test','{}','{}',$3)`, []any{mandateID, orgID, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status)
		  values ($1,$2,$3,'test',1,'running')`, []any{taskID, mandateID, orgID}},
	}
	for _, st := range stmts {
		if _, err := conn.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed exec %q: %v", st.sql, err)
		}
	}
	return orgID, mandateID, taskID
}

// handleFor builds a lease-fenced Handle for a leased operation, the way the
// runner does, so a test can drive a driver directly.
func handleFor(s *storage.Store, clock shadway.Clock, token string, op storage.Operation) *Handle {
	return &Handle{store: s, clock: clock, token: token, op: op}
}

// findOp returns the leased operation with the given id, failing if the lease
// batch did not include it.
func findOp(t *testing.T, ops []storage.Operation, id string) storage.Operation {
	t.Helper()
	for _, op := range ops {
		if op.ID == id {
			return op
		}
	}
	t.Fatalf("lease did not include operation %s", id)
	return storage.Operation{}
}

// discardLogger is a logger that drops output, so a test's runner stays quiet.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// leaseInvocation leases one invocation the way the runner's batch lease does,
// but only that row. The batch lease takes the oldest runnable rows across the
// whole shared test database, so leftovers from other tests, or another package
// leasing at the same moment, could take or crowd out the row a test just made.
func leaseInvocation(t *testing.T, s *storage.Store, token, id string) storage.OperationInvocation {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv(storageEnvDatabaseURL))
	if err != nil {
		t.Fatalf("lease connect: %v", err)
	}
	defer conn.Close(ctx)
	tag, err := conn.Exec(ctx, `update operation_invocations set
	  lease_token = $1, lease_expires_at = now() + interval '1 minute', status = 'running',
	  started_at = coalesce(started_at, now()), attempts = attempts + 1
	where id = $2 and (status = 'queued' or (status = 'running' and (lease_expires_at is null or lease_expires_at < now())))`, token, id)
	if err != nil {
		t.Fatalf("lease invocation %s: %v", id, err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("lease did not claim %s", id)
	}
	inv, err := s.GetOperationInvocation(ctx, id)
	if err != nil {
		t.Fatalf("get leased invocation %s: %v", id, err)
	}
	return inv
}
