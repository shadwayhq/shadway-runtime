package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrNotWorkspaceMember refuses a role member the identity provider never
// placed in the workspace.
var ErrNotWorkspaceMember = errors.New("storage: person is not a member of the workspace")

// ErrRoleInUse refuses to delete a role that pending approvals are routed to.
var ErrRoleInUse = errors.New("storage: workspace role has pending approvals")

// WorkspaceRole is a named group of people approvals can be routed to.
type WorkspaceRole struct {
	ID          string
	OrgID       string
	Mode        string
	Name        string
	Description string
	CreatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Members     []WorkspaceRoleMember
}

// WorkspaceRoleMember is one person in a role.
type WorkspaceRoleMember struct {
	UserID  string
	AddedBy string
	AddedAt time.Time
}

// NewWorkspaceRole is a role to create with its first members.
type NewWorkspaceRole struct {
	ID          string
	OrgID       string
	Mode        string
	Name        string
	Description string
	CreatedBy   string
	Members     []string
}

// CreateWorkspaceRole inserts a role and its first members atomically. A name
// already used in the workspace and mode returns ErrAlreadyExists; a member
// the workspace does not know returns ErrNotWorkspaceMember.
func (s *Store) CreateWorkspaceRole(ctx context.Context, r NewWorkspaceRole) (WorkspaceRole, error) {
	var out WorkspaceRole
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.InsertWorkspaceRole(ctx, sqlcgen.InsertWorkspaceRoleParams{
			ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, Name: r.Name, Description: r.Description, CreatedBy: r.CreatedBy,
		})
		if isUniqueViolation(err, "workspace_roles_name_idx") {
			return ErrAlreadyExists
		}
		if err != nil {
			return fmt.Errorf("storage: insert workspace role: %w", err)
		}
		for _, user := range r.Members {
			if err := addRoleMember(ctx, q, row, user, r.CreatedBy); err != nil {
				return err
			}
		}
		out, err = loadRole(ctx, q, row)
		return err
	})
	return out, err
}

// GetWorkspaceRole reads one role and its members within a tenant and mode.
func (s *Store) GetWorkspaceRole(ctx context.Context, id, orgID, mode string) (WorkspaceRole, error) {
	row, err := s.q.GetWorkspaceRole(ctx, sqlcgen.GetWorkspaceRoleParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkspaceRole{}, ErrNotFound
	}
	if err != nil {
		return WorkspaceRole{}, fmt.Errorf("storage: get workspace role %s: %w", id, err)
	}
	return loadRole(ctx, s.q, row)
}

// ListWorkspaceRoles returns roles newest first with their members.
func (s *Store) ListWorkspaceRoles(
	ctx context.Context,
	orgID, mode string,
	limit int32,
	afterCreated *time.Time,
	afterID *string,
) ([]WorkspaceRole, error) {
	rows, err := s.q.ListWorkspaceRoles(ctx, sqlcgen.ListWorkspaceRolesParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list workspace roles: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	roleIDs := make([]string, len(rows))
	for i, row := range rows {
		roleIDs[i] = row.ID
	}
	members, err := s.q.ListWorkspaceRoleMembers(ctx, roleIDs)
	if err != nil {
		return nil, fmt.Errorf("storage: list workspace role members: %w", err)
	}
	byRole := make(map[string][]WorkspaceRoleMember, len(rows))
	for _, m := range members {
		byRole[m.RoleID] = append(byRole[m.RoleID], WorkspaceRoleMember{UserID: m.UserID, AddedBy: m.AddedBy, AddedAt: m.AddedAt})
	}
	out := make([]WorkspaceRole, len(rows))
	for i, row := range rows {
		out[i] = roleFromRow(row, byRole[row.ID])
	}
	return out, nil
}

// WorkspaceRoleChange is a serialized edit to one role: a rename, a new
// description, and members to add or remove. Nil fields are left alone.
type WorkspaceRoleChange struct {
	Name        *string
	Description *string
	Add         []string
	Remove      []string
	By          string
}

// ChangeWorkspaceRole applies an edit under the role's row lock and returns the
// role as it now reads. Adding a present member or removing an absent one is a
// no-op, so a retried command converges on the same membership.
func (s *Store) ChangeWorkspaceRole(ctx context.Context, id, orgID, mode string, c WorkspaceRoleChange) (WorkspaceRole, error) {
	var out WorkspaceRole
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockWorkspaceRole(ctx, sqlcgen.LockWorkspaceRoleParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock workspace role %s: %w", id, err)
		}
		if c.Name != nil || c.Description != nil {
			name, description := row.Name, row.Description
			if c.Name != nil {
				name = *c.Name
			}
			if c.Description != nil {
				description = *c.Description
			}
			row, err = q.UpdateWorkspaceRole(ctx, sqlcgen.UpdateWorkspaceRoleParams{
				ID: id, OrgID: orgID, Mode: mode, Name: name, Description: description,
			})
			if isUniqueViolation(err, "workspace_roles_name_idx") {
				return ErrAlreadyExists
			}
			if err != nil {
				return fmt.Errorf("storage: update workspace role %s: %w", id, err)
			}
		}
		for _, user := range c.Add {
			if err := addRoleMember(ctx, q, row, user, c.By); err != nil {
				return err
			}
		}
		for _, user := range c.Remove {
			if _, err := q.RemoveWorkspaceRoleMember(ctx, sqlcgen.RemoveWorkspaceRoleMemberParams{RoleID: id, UserID: user}); err != nil {
				return fmt.Errorf("storage: remove workspace role member: %w", err)
			}
		}
		if len(c.Add) > 0 || len(c.Remove) > 0 {
			if err := q.TouchWorkspaceRole(ctx, id); err != nil {
				return fmt.Errorf("storage: touch workspace role %s: %w", id, err)
			}
			row, err = q.GetWorkspaceRole(ctx, sqlcgen.GetWorkspaceRoleParams{ID: id, OrgID: orgID, Mode: mode})
			if err != nil {
				return fmt.Errorf("storage: reload workspace role %s: %w", id, err)
			}
		}
		out, err = loadRole(ctx, q, row)
		return err
	})
	return out, err
}

// DeleteWorkspaceRole removes a role and its members. A role pending asks are
// routed to returns ErrRoleInUse, so a waiting decision never loses the people
// who can make it.
func (s *Store) DeleteWorkspaceRole(ctx context.Context, id, orgID, mode string) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.LockWorkspaceRole(ctx, sqlcgen.LockWorkspaceRoleParams{ID: id, OrgID: orgID, Mode: mode}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("storage: lock workspace role %s: %w", id, err)
		}
		inUse, err := roleHasPendingRoutes(ctx, q, id, orgID, mode)
		if err != nil {
			return err
		}
		if inUse {
			return ErrRoleInUse
		}
		if _, err := q.DeleteWorkspaceRole(ctx, sqlcgen.DeleteWorkspaceRoleParams{ID: id, OrgID: orgID, Mode: mode}); err != nil {
			return fmt.Errorf("storage: delete workspace role %s: %w", id, err)
		}
		return nil
	})
}

// IsWorkspaceRoleMember reports whether the person fills the role in the
// tenant and mode.
func (s *Store) IsWorkspaceRoleMember(ctx context.Context, roleID, orgID, mode, userID string) (bool, error) {
	ok, err := s.q.IsWorkspaceRoleMember(ctx, sqlcgen.IsWorkspaceRoleMemberParams{
		RoleID: roleID, OrgID: orgID, Mode: mode, UserID: userID,
	})
	if err != nil {
		return false, fmt.Errorf("storage: check workspace role member: %w", err)
	}
	return ok, nil
}

func addRoleMember(ctx context.Context, q *sqlcgen.Queries, role sqlcgen.WorkspaceRole, user, by string) error {
	known, err := q.IsWorkspaceMember(ctx, sqlcgen.IsWorkspaceMemberParams{OrganizationID: role.OrgID, ExternalUserID: user})
	if err != nil {
		return fmt.Errorf("storage: check workspace member: %w", err)
	}
	if !known {
		return ErrNotWorkspaceMember
	}
	if _, err := q.AddWorkspaceRoleMember(ctx, sqlcgen.AddWorkspaceRoleMemberParams{
		RoleID: role.ID, OrgID: role.OrgID, Mode: role.Mode, UserID: user, AddedBy: by,
	}); err != nil {
		return fmt.Errorf("storage: add workspace role member: %w", err)
	}
	return nil
}

func loadRole(ctx context.Context, q *sqlcgen.Queries, row sqlcgen.WorkspaceRole) (WorkspaceRole, error) {
	members, err := q.ListWorkspaceRoleMembers(ctx, []string{row.ID})
	if err != nil {
		return WorkspaceRole{}, fmt.Errorf("storage: list workspace role members: %w", err)
	}
	out := make([]WorkspaceRoleMember, len(members))
	for i, m := range members {
		out[i] = WorkspaceRoleMember{UserID: m.UserID, AddedBy: m.AddedBy, AddedAt: m.AddedAt}
	}
	return roleFromRow(row, out), nil
}

func roleFromRow(row sqlcgen.WorkspaceRole, members []WorkspaceRoleMember) WorkspaceRole {
	return WorkspaceRole{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Name: row.Name, Description: row.Description,
		CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Members: members,
	}
}
