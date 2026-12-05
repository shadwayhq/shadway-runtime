package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// GetWorkspaceLimits serves every member: whoever launches a task needs to know
// the limits it will be held to.
func (s *Server) GetWorkspaceLimits(ctx context.Context, _ gen.GetWorkspaceLimitsRequestObject) (gen.GetWorkspaceLimitsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.workspaceLimits == nil {
		return nil, workspaceLimitsUnavailable()
	}
	snapshot, err := s.workspaceLimits.Snapshot(ctx, p.OrgID)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetWorkspaceLimits200JSONResponse(workspaceLimitsView(snapshot)), nil
}

// UpdateWorkspaceLimits follows the model policy rule: the limits decide how
// much money the workspace's tasks may move, so only a human billing admin may
// change them.
func (s *Server) UpdateWorkspaceLimits(ctx context.Context, req gen.UpdateWorkspaceLimitsRequestObject) (gen.UpdateWorkspaceLimitsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if p.HumanUserID == "" || !p.BillingAdmin {
		return nil, workspaceLimitsError(workspacelimits.ErrPermission)
	}
	if s.workspaceLimits == nil {
		return nil, workspaceLimitsUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	snapshot, err := s.workspaceLimits.Update(ctx, workspacelimits.Actor{OrgID: p.OrgID, UserID: p.HumanUserID, CanManage: true}, workspacelimits.Limits{
		Currency:            req.Body.Currency,
		TaskSpendMaximum:    req.Body.TaskSpendMaximum,
		MonthlySpendMaximum: req.Body.MonthlySpendMaximum,
		TaskActionMaximum:   req.Body.TaskActionMaximum,
	})
	if err != nil {
		return nil, workspaceLimitsError(err)
	}
	return gen.UpdateWorkspaceLimits200JSONResponse(workspaceLimitsView(snapshot)), nil
}

func workspaceLimitsView(s workspacelimits.Snapshot) gen.WorkspaceLimits {
	return gen.WorkspaceLimits{
		Object:              gen.WorkspaceLimitsObjectWorkspaceLimits,
		Currency:            s.Limits.Currency,
		TaskSpendMaximum:    s.Limits.TaskSpendMaximum,
		MonthlySpendMaximum: s.Limits.MonthlySpendMaximum,
		TaskActionMaximum:   s.Limits.TaskActionMaximum,
		MonthSpend:          s.MonthSpend,
		MonthStartsAt:       s.MonthStartsAt,
		UpdatedAt:           s.Limits.UpdatedAt,
	}
}

func workspaceLimitsUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "Workspace limits are unavailable on this deployment.")
}

func workspaceLimitsError(err error) error {
	var input *workspacelimits.InputError
	switch {
	case errors.Is(err, workspacelimits.ErrPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with billing-management permission is required.")
	case errors.As(err, &input):
		return apierror.New(apierror.CodeInvalidParameter, input.Message).WithParam(input.Param)
	default:
		return apierror.Internal(err)
	}
}
