package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListWorkspaceRoles serves every member: whoever sets up a job needs to pick
// who its approvals go to.
func (s *Server) ListWorkspaceRoles(ctx context.Context, req gen.ListWorkspaceRolesRequestObject) (gen.ListWorkspaceRolesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	page, err := s.workspaceRoles.ListRoles(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, workspaceRoleError(err)
	}
	data := make([]gen.WorkspaceRole, len(page.Roles))
	for i, role := range page.Roles {
		data[i] = workspaceRoleView(role)
	}
	return gen.ListWorkspaceRoles200JSONResponse{
		WorkspaceRoleListResponseJSONResponse: gen.WorkspaceRoleListResponseJSONResponse{
			Body: gen.WorkspaceRoleList{
				Object: gen.WorkspaceRoleListObjectList, Data: data,
				HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}

// CreateWorkspaceRole is admin-only: a role decides who may approve work.
func (s *Server) CreateWorkspaceRole(ctx context.Context, req gen.CreateWorkspaceRoleRequestObject) (gen.CreateWorkspaceRoleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "manage workspace roles"); err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	role, err := s.workspaceRoles.CreateRole(ctx, p.OrgID, p.Mode, p.ActorID, service.NewRole{
		Name: req.Body.Name, Description: derefStr(req.Body.Description), Members: derefSlice(req.Body.Members),
	})
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.CreateWorkspaceRole201JSONResponse{
		WorkspaceRoleResponseJSONResponse: gen.WorkspaceRoleResponseJSONResponse{Body: workspaceRoleView(role)},
	}, nil
}

// GetWorkspaceRole serves every member.
func (s *Server) GetWorkspaceRole(ctx context.Context, req gen.GetWorkspaceRoleRequestObject) (gen.GetWorkspaceRoleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	role, err := s.workspaceRoles.Role(ctx, p.OrgID, p.Mode, req.WorkspaceRoleId)
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.GetWorkspaceRole200JSONResponse{
		WorkspaceRoleResponseJSONResponse: gen.WorkspaceRoleResponseJSONResponse{Body: workspaceRoleView(role)},
	}, nil
}

// UpdateWorkspaceRole renames a role. Admin-only.
func (s *Server) UpdateWorkspaceRole(ctx context.Context, req gen.UpdateWorkspaceRoleRequestObject) (gen.UpdateWorkspaceRoleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "manage workspace roles"); err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	if req.Body == nil || (req.Body.Name == nil && req.Body.Description == nil) {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Set name or description.")
	}
	role, err := s.workspaceRoles.RenameRole(ctx, p.OrgID, p.Mode, p.ActorID, req.WorkspaceRoleId, req.Body.Name, req.Body.Description)
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.UpdateWorkspaceRole200JSONResponse{
		WorkspaceRoleResponseJSONResponse: gen.WorkspaceRoleResponseJSONResponse{Body: workspaceRoleView(role)},
	}, nil
}

// DeleteWorkspaceRole deletes a role. Admin-only.
func (s *Server) DeleteWorkspaceRole(ctx context.Context, req gen.DeleteWorkspaceRoleRequestObject) (gen.DeleteWorkspaceRoleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "manage workspace roles"); err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	if err := s.workspaceRoles.DeleteRole(ctx, p.OrgID, p.Mode, req.WorkspaceRoleId); err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.DeleteWorkspaceRole204Response{}, nil
}

// AddWorkspaceRoleMembers adds people to a role. Admin-only.
func (s *Server) AddWorkspaceRoleMembers(ctx context.Context, req gen.AddWorkspaceRoleMembersRequestObject) (gen.AddWorkspaceRoleMembersResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "manage workspace roles"); err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	role, err := s.workspaceRoles.AddMembers(ctx, p.OrgID, p.Mode, p.ActorID, req.WorkspaceRoleId, req.Body.Users)
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.AddWorkspaceRoleMembers200JSONResponse{
		WorkspaceRoleResponseJSONResponse: gen.WorkspaceRoleResponseJSONResponse{Body: workspaceRoleView(role)},
	}, nil
}

// RemoveWorkspaceRoleMembers removes people from a role. Admin-only.
func (s *Server) RemoveWorkspaceRoleMembers(ctx context.Context, req gen.RemoveWorkspaceRoleMembersRequestObject) (gen.RemoveWorkspaceRoleMembersResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "manage workspace roles"); err != nil {
		return nil, err
	}
	if s.workspaceRoles == nil {
		return nil, workspaceRolesUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	role, err := s.workspaceRoles.RemoveMembers(ctx, p.OrgID, p.Mode, p.ActorID, req.WorkspaceRoleId, req.Body.Users)
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.RemoveWorkspaceRoleMembers200JSONResponse{
		WorkspaceRoleResponseJSONResponse: gen.WorkspaceRoleResponseJSONResponse{Body: workspaceRoleView(role)},
	}, nil
}

func workspaceRoleView(role storage.WorkspaceRole) gen.WorkspaceRole {
	members := make([]gen.WorkspaceRoleMember, len(role.Members))
	for i, m := range role.Members {
		members[i] = gen.WorkspaceRoleMember{User: m.UserID, AddedAt: m.AddedAt}
	}
	return gen.WorkspaceRole{
		Id: role.ID, Object: gen.WorkspaceRoleObjectWorkspaceRole, Name: role.Name,
		Description: role.Description, Members: members,
		CreatedAt: role.CreatedAt, UpdatedAt: role.UpdatedAt, Livemode: role.Mode == "live",
	}
}

func workspaceRolesUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "Workspace roles are unavailable on this deployment.")
}

func workspaceRoleError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return apierror.New(apierror.CodeResourceMissing, "No such workspace role.")
	}
	if errors.Is(err, storage.ErrRoleInUse) {
		return apierror.New(apierror.CodeInvalidState, "Pending approvals are routed to this role. Decide them before deleting it.")
	}
	var domainErr *ontology.Error
	if errors.As(err, &domainErr) {
		return compileError(domainErr)
	}
	return apierror.Internal(err)
}
