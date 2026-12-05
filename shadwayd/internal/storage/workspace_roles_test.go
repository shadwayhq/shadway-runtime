package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// seedPerson places a person in the workspace the way a Clerk session does and
// returns their user id.
func seedPerson(t *testing.T, s *Store, orgID string) string {
	t.Helper()
	ctx := context.Background()
	user := ids.New("user")
	actor := ids.New("act")
	if _, err := s.pool.Exec(ctx, `insert into actors (id, org_id, mode, type, display_name) values ($1, $2, 'live', 'human', 'Person')`, actor, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `insert into federated_users (provider, external_user_id, organization_id, actor_id) values ('clerk', $1, $2, $3)`, user, orgID, actor); err != nil {
		t.Fatalf("seed person: %v", err)
	}
	return user
}

func TestWorkspaceRolesAreScopedAndMembershipConverges(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	other := seedOrg(t, s)
	ada, bob := seedPerson(t, s, org), seedPerson(t, s, org)
	stranger := seedPerson(t, s, other)

	role, err := s.CreateWorkspaceRole(ctx, NewWorkspaceRole{
		ID: ids.New("wrl"), OrgID: org, Mode: "live", Name: "Finance", CreatedBy: "act_x", Members: []string{ada},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(role.Members) != 1 || role.Members[0].UserID != ada {
		t.Fatalf("members = %+v", role.Members)
	}

	// Names are unique per workspace and mode, ignoring case; the other mode and
	// the other workspace may reuse them.
	if _, err := s.CreateWorkspaceRole(ctx, NewWorkspaceRole{ID: ids.New("wrl"), OrgID: org, Mode: "live", Name: "finance", CreatedBy: "a"}); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.CreateWorkspaceRole(ctx, NewWorkspaceRole{ID: ids.New("wrl"), OrgID: org, Mode: "test", Name: "Finance", CreatedBy: "a"}); err != nil {
		t.Fatalf("same name in test mode: %v", err)
	}
	if _, err := s.CreateWorkspaceRole(ctx, NewWorkspaceRole{ID: ids.New("wrl"), OrgID: other, Mode: "live", Name: "Finance", CreatedBy: "a"}); err != nil {
		t.Fatalf("same name in another workspace: %v", err)
	}

	// A person from another workspace can never join, and the failed add leaves
	// no partial membership behind.
	if _, err := s.ChangeWorkspaceRole(ctx, role.ID, org, "live", WorkspaceRoleChange{Add: []string{bob, stranger}, By: "a"}); !errors.Is(err, ErrNotWorkspaceMember) {
		t.Fatalf("stranger add: %v", err)
	}
	if ok, _ := s.IsWorkspaceRoleMember(ctx, role.ID, org, "live", bob); ok {
		t.Fatal("a failed add kept a member")
	}

	// Adding twice and removing an absent person converge.
	for range 2 {
		if role, err = s.ChangeWorkspaceRole(ctx, role.ID, org, "live", WorkspaceRoleChange{Add: []string{bob}, By: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(role.Members) != 2 {
		t.Fatalf("members after double add = %+v", role.Members)
	}
	if role, err = s.ChangeWorkspaceRole(ctx, role.ID, org, "live", WorkspaceRoleChange{Remove: []string{ada, "user_absent"}, By: "a"}); err != nil {
		t.Fatal(err)
	}
	if len(role.Members) != 1 || role.Members[0].UserID != bob {
		t.Fatalf("members after remove = %+v", role.Members)
	}

	// Tenant and mode isolation on every read and write.
	if _, err := s.GetWorkspaceRole(ctx, role.ID, other, "live"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant get: %v", err)
	}
	if _, err := s.GetWorkspaceRole(ctx, role.ID, org, "test"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-mode get: %v", err)
	}
	if ok, _ := s.IsWorkspaceRoleMember(ctx, role.ID, org, "test", bob); ok {
		t.Fatal("membership leaked across modes")
	}
	if err := s.DeleteWorkspaceRole(ctx, role.ID, other, "live"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant delete: %v", err)
	}
	rows, err := s.ListWorkspaceRoles(ctx, org, "live", 10, nil, nil)
	if err != nil || len(rows) != 1 || rows[0].ID != role.ID || len(rows[0].Members) != 1 {
		t.Fatalf("list = %+v, %v", rows, err)
	}

	name := "Finance team"
	if role, err = s.ChangeWorkspaceRole(ctx, role.ID, org, "live", WorkspaceRoleChange{Name: &name}); err != nil || role.Name != name {
		t.Fatalf("rename = %+v, %v", role, err)
	}
	if err := s.DeleteWorkspaceRole(ctx, role.ID, org, "live"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkspaceRole(ctx, role.ID, org, "live"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted role still readable: %v", err)
	}
}
