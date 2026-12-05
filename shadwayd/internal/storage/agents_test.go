package storage

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// seedOrg inserts a bare organization and returns its id.
func seedOrg(t *testing.T, s *Store) string {
	t.Helper()
	orgID := ids.New("org")
	if err := s.CreateOrganization(context.Background(), orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	return orgID
}

// TestAgentRevisionsAreImmutableAcrossEdits is the load-bearing agent guarantee:
// a create writes revision 1, an edit to a pinned field appends revision 2
// without touching revision 1, and an edit to only status or metadata cuts no
// new revision at all. A mandate pins a specific revision, so this is what makes
// "editing the agent doesn't rewrite work already under way" true.
func TestAgentRevisionsAreImmutableAcrossEdits(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	agent, err := s.CreateAgent(ctx, NewAgent{
		OrgID: orgID, Mode: "test", Name: "Procurement", Model: "anthropic/claude-opus",
		Instructions: "Original.", Capabilities: []string{"email"}, Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if agent.CurrentRevision != 1 {
		t.Fatalf("current_revision after create = %d, want 1", agent.CurrentRevision)
	}
	if got := countRevisions(t, s, agent.ID); got != 1 {
		t.Fatalf("revision count after create = %d, want 1", got)
	}

	// A status-only edit is head-only: no new revision.
	disabled := "disabled"
	updated, err := s.UpdateAgent(ctx, agent.ID, orgID, "test", AgentPatch{Status: &disabled})
	if err != nil {
		t.Fatalf("status-only update: %v", err)
	}
	if updated.CurrentRevision != 1 {
		t.Errorf("current_revision after status-only edit = %d, want 1 (no new revision)", updated.CurrentRevision)
	}
	if got := countRevisions(t, s, agent.ID); got != 1 {
		t.Errorf("revision count after status-only edit = %d, want 1", got)
	}

	// A pinned-field edit appends revision 2 and bumps the head.
	newInstr := "Revised."
	updated, err = s.UpdateAgent(ctx, agent.ID, orgID, "test", AgentPatch{Instructions: &newInstr})
	if err != nil {
		t.Fatalf("instructions update: %v", err)
	}
	if updated.CurrentRevision != 2 {
		t.Errorf("current_revision after pinned edit = %d, want 2", updated.CurrentRevision)
	}
	if updated.Instructions != "Revised." {
		t.Errorf("head instructions = %q, want Revised.", updated.Instructions)
	}
	if got := countRevisions(t, s, agent.ID); got != 2 {
		t.Errorf("revision count after pinned edit = %d, want 2", got)
	}
	// Revision 1 still holds the original: the edit did not reach back into it.
	if got := revisionInstructions(t, s, agent.ID, 1); got != "Original." {
		t.Errorf("revision 1 instructions = %q, want Original. (must be immutable)", got)
	}
}

// TestGetAgentIsScopedToOrgAndMode proves an agent is invisible outside its own
// organization and mode — the tenant/livemode isolation every read depends on.
func TestGetAgentIsScopedToOrgAndMode(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)

	agent, err := s.CreateAgent(ctx, NewAgent{
		OrgID: orgID, Mode: "test", Name: "A", Model: "anthropic/claude-opus", Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	if _, err := s.GetAgent(ctx, agent.ID, orgID, "live"); err != ErrNotFound {
		t.Errorf("get in wrong mode = %v, want ErrNotFound", err)
	}
	if _, err := s.GetAgent(ctx, agent.ID, ids.New("org"), "test"); err != ErrNotFound {
		t.Errorf("get in wrong org = %v, want ErrNotFound", err)
	}
}

func countRevisions(t *testing.T, s *Store, agentID string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(),
		`select count(*) from agent_revisions where agent_id = $1`, agentID).Scan(&n); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	return n
}

func revisionInstructions(t *testing.T, s *Store, agentID string, revision int) string {
	t.Helper()
	var instr string
	if err := s.pool.QueryRow(context.Background(),
		`select instructions from agent_revisions where agent_id = $1 and revision = $2`,
		agentID, revision).Scan(&instr); err != nil {
		t.Fatalf("read revision %d: %v", revision, err)
	}
	return instr
}
