package service

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	maxRoleNameRunes        = 100
	maxRoleDescriptionRunes = 500
	maxRoleMembers          = 500
)

// WorkspaceRoles manages the named groups of people approvals are routed to.
// Roles are scoped to one workspace and mode. The handlers gate every change
// on the workspace admin role; this service owns validation and consistency.
type WorkspaceRoles struct {
	store *storage.Store
}

// NewWorkspaceRoles builds the role use-cases.
func NewWorkspaceRoles(store *storage.Store) *WorkspaceRoles {
	return &WorkspaceRoles{store: store}
}

// NewRole is a role to create with its first members.
type NewRole struct {
	Name        string
	Description string
	Members     []string
}

// RolePage is one cursor page of roles.
type RolePage struct {
	Roles      []storage.WorkspaceRole
	HasMore    bool
	NextCursor string
}

// CreateRole validates and creates a role.
func (s *WorkspaceRoles) CreateRole(ctx context.Context, orgID, mode, actorID string, r NewRole) (storage.WorkspaceRole, error) {
	name, err := roleName(r.Name)
	if err != nil {
		return storage.WorkspaceRole{}, err
	}
	description, err := roleDescription(r.Description)
	if err != nil {
		return storage.WorkspaceRole{}, err
	}
	members, err := roleUsers("members", r.Members, maxRoleMembers)
	if err != nil {
		return storage.WorkspaceRole{}, err
	}
	role, err := s.store.CreateWorkspaceRole(ctx, storage.NewWorkspaceRole{
		ID: ids.New("wrl"), OrgID: orgID, Mode: mode, Name: name, Description: description,
		CreatedBy: actorID, Members: members,
	})
	if errors.Is(err, storage.ErrNotWorkspaceMember) {
		return storage.WorkspaceRole{}, roleParam("members", "every person must already be a member of the workspace")
	}
	return role, roleError(err)
}

// Role reads one role within the tenant and mode.
func (s *WorkspaceRoles) Role(ctx context.Context, orgID, mode, id string) (storage.WorkspaceRole, error) {
	role, err := s.store.GetWorkspaceRole(ctx, id, orgID, mode)
	return role, roleError(err)
}

// ListRoles returns roles newest first.
func (s *WorkspaceRoles) ListRoles(ctx context.Context, orgID, mode string, limit int, after string) (RolePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return RolePage{}, err
	}
	rows, err := s.store.ListWorkspaceRoles(ctx, orgID, mode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return RolePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(r storage.WorkspaceRole) (time.Time, string) {
		return r.CreatedAt, r.ID
	})
	return RolePage{Roles: page, HasMore: hasMore, NextCursor: next}, nil
}

// RenameRole changes a role's name or description. Nil leaves a field alone.
func (s *WorkspaceRoles) RenameRole(ctx context.Context, orgID, mode, actorID, id string, name, description *string) (storage.WorkspaceRole, error) {
	change := storage.WorkspaceRoleChange{By: actorID}
	if name != nil {
		n, err := roleName(*name)
		if err != nil {
			return storage.WorkspaceRole{}, err
		}
		change.Name = &n
	}
	if description != nil {
		d, err := roleDescription(*description)
		if err != nil {
			return storage.WorkspaceRole{}, err
		}
		change.Description = &d
	}
	role, err := s.store.ChangeWorkspaceRole(ctx, id, orgID, mode, change)
	return role, roleError(err)
}

// AddMembers adds people to a role. A person already in it is left alone, so a
// retried command converges.
func (s *WorkspaceRoles) AddMembers(ctx context.Context, orgID, mode, actorID, id string, users []string) (storage.WorkspaceRole, error) {
	add, err := roleUsers("users", users, 100)
	if err != nil {
		return storage.WorkspaceRole{}, err
	}
	if len(add) == 0 {
		return storage.WorkspaceRole{}, roleParam("users", "list at least one person")
	}
	current, err := s.store.GetWorkspaceRole(ctx, id, orgID, mode)
	if err != nil {
		return storage.WorkspaceRole{}, roleError(err)
	}
	if len(current.Members)+len(add) > maxRoleMembers {
		return storage.WorkspaceRole{}, roleParam("users", "a role can have at most 500 people")
	}
	role, err := s.store.ChangeWorkspaceRole(ctx, id, orgID, mode, storage.WorkspaceRoleChange{Add: add, By: actorID})
	return role, roleError(err)
}

// RemoveMembers removes people from a role. A person not in it is ignored.
func (s *WorkspaceRoles) RemoveMembers(ctx context.Context, orgID, mode, actorID, id string, users []string) (storage.WorkspaceRole, error) {
	remove, err := roleUsers("users", users, 100)
	if err != nil {
		return storage.WorkspaceRole{}, err
	}
	if len(remove) == 0 {
		return storage.WorkspaceRole{}, roleParam("users", "list at least one person")
	}
	role, err := s.store.ChangeWorkspaceRole(ctx, id, orgID, mode, storage.WorkspaceRoleChange{Remove: remove, By: actorID})
	return role, roleError(err)
}

// DeleteRole deletes a role.
func (s *WorkspaceRoles) DeleteRole(ctx context.Context, orgID, mode, id string) error {
	return roleError(s.store.DeleteWorkspaceRole(ctx, id, orgID, mode))
}

func roleName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxRoleNameRunes {
		return "", roleParam("name", "name must contain 1 to 100 characters")
	}
	return name, nil
}

func roleDescription(description string) (string, error) {
	description = strings.TrimSpace(description)
	if utf8.RuneCountInString(description) > maxRoleDescriptionRunes {
		return "", roleParam("description", "description must contain at most 500 characters")
	}
	return description, nil
}

// roleUsers trims, deduplicates and bounds a list of person ids, keeping the
// caller's order.
func roleUsers(param string, users []string, limit int) ([]string, error) {
	if len(users) > limit {
		return nil, roleParam(param, "too many people in one request")
	}
	seen := make(map[string]struct{}, len(users))
	out := make([]string, 0, len(users))
	for _, u := range users {
		u = strings.TrimSpace(u)
		if u == "" || len(u) > 200 {
			return nil, roleParam(param, "each person must be a user id of 1 to 200 characters")
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	return out, nil
}

func roleParam(param, msg string) error {
	return &ontology.Error{Code: ontology.CodeInvalidParameter, Param: param, Msg: msg}
}

// roleError maps storage refusals to caller-facing errors and passes
// everything else through.
func roleError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrAlreadyExists):
		return roleParam("name", "another role in this workspace already has that name")
	case errors.Is(err, storage.ErrNotWorkspaceMember):
		return roleParam("users", "every person must already be a member of the workspace")
	default:
		return err
	}
}
