package handlers

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// GetApprovalRouting serves every member: whoever sets up a job sees who its
// approvals will go to by default.
func (s *Server) GetApprovalRouting(ctx context.Context, _ gen.GetApprovalRoutingRequestObject) (gen.GetApprovalRoutingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.approvalRouting == nil {
		return nil, approvalRoutingUnavailable()
	}
	defaults, err := s.approvalRouting.Defaults(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetApprovalRouting200JSONResponse{
		ApprovalRoutingResponseJSONResponse: gen.ApprovalRoutingResponseJSONResponse{Body: approvalRoutingView(defaults, p.Mode)},
	}, nil
}

// UpdateApprovalRouting replaces the default routing. Admin-only: it decides
// who may approve the workspace's work.
func (s *Server) UpdateApprovalRouting(ctx context.Context, req gen.UpdateApprovalRoutingRequestObject) (gen.UpdateApprovalRoutingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change approval routing"); err != nil {
		return nil, err
	}
	if s.approvalRouting == nil {
		return nil, approvalRoutingUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	defaults, err := s.approvalRouting.SetDefaults(ctx, p.OrgID, p.Mode, p.ActorID, req.Body.Routes)
	if err != nil {
		return nil, workspaceRoleError(err)
	}
	return gen.UpdateApprovalRouting200JSONResponse{
		ApprovalRoutingResponseJSONResponse: gen.ApprovalRoutingResponseJSONResponse{Body: approvalRoutingView(defaults, p.Mode)},
	}, nil
}

func approvalRoutingView(d service.RoutingDefaults, mode string) gen.ApprovalRouting {
	view := gen.ApprovalRouting{
		Object: gen.ApprovalRoutingObjectApprovalRouting, Routes: ontology.ApprovalRoutesView(d.Routing),
		Livemode: mode == "live",
	}
	if d.UpdatedAt != nil {
		at := gen.NullableTimestamp(*d.UpdatedAt)
		view.UpdatedAt = &at
	}
	return view
}

func approvalRoutingUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "Approval routing is unavailable on this deployment.")
}
