package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/approvalview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListApprovals returns one tenant's decision requests newest first.
func (s *Server) ListApprovals(
	ctx context.Context,
	req gen.ListApprovalsRequestObject,
) (gen.ListApprovalsResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	statuses := make([]string, 0)
	if req.Params.Status != nil {
		statuses = make([]string, len(*req.Params.Status))
		for i, status := range *req.Params.Status {
			statuses[i] = string(status)
		}
	}
	var kinds []string
	if req.Params.Kind != nil {
		for _, kind := range *req.Params.Kind {
			kinds = append(kinds, string(kind))
		}
	}
	page, err := s.approvals.ListApprovals(
		ctx,
		principal.OrgID,
		principal.Mode,
		service.ApprovalQuery{Statuses: statuses, Kinds: kinds, Mandate: derefStr(req.Params.Mandate)},
		resolveLimit(req.Params.Limit),
		derefStr(req.Params.After),
	)
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(
				apierror.CodeInvalidParameter,
				"The pagination cursor is not valid.",
			).WithParam("after")
		}
		return nil, approvalError(err)
	}
	data := make([]gen.Approval, len(page.Approvals))
	for i, approval := range page.Approvals {
		view, err := approvalview.Project(approval)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListApprovals200JSONResponse{
		ApprovalListResponseJSONResponse: gen.ApprovalListResponseJSONResponse{
			Body: gen.ApprovalList{
				Object: gen.ApprovalListObjectList, Data: data,
				HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}

// GetApproval returns one scoped decision request.
func (s *Server) GetApproval(
	ctx context.Context,
	req gen.GetApprovalRequestObject,
) (gen.GetApprovalResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	approval, err := s.approvals.Approval(ctx, principal.OrgID, principal.Mode, req.ApprovalId)
	if err != nil {
		return nil, approvalError(err)
	}
	view, err := approvalview.Project(approval)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetApproval200JSONResponse{
		ApprovalResponseJSONResponse: gen.ApprovalResponseJSONResponse{Body: view},
	}, nil
}

// Approve authorizes the captured action and resumes its waiting run.
func (s *Server) Approve(
	ctx context.Context,
	req gen.ApproveRequestObject,
) (gen.ApproveResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var reason string
	var inputs map[string]string
	var remember bool
	if req.Body != nil {
		reason = derefStr(req.Body.Reason)
		remember = req.Body.Remember != nil && *req.Body.Remember
		if req.Body.Inputs != nil {
			inputs = *req.Body.Inputs
		}
	}
	approval, err := s.approvals.ResolveApproval(
		ctx,
		principal.OrgID,
		principal.Mode,
		deciderOf(principal),
		req.ApprovalId,
		true,
		reason,
		inputs,
		remember,
	)
	if err != nil {
		return nil, approvalError(err)
	}
	view, err := approvalview.Project(approval)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.Approve200JSONResponse{
		ApprovalResponseJSONResponse: gen.ApprovalResponseJSONResponse{Body: view},
	}, nil
}

// Reject declines the captured action and resumes its waiting run.
func (s *Server) Reject(
	ctx context.Context,
	req gen.RejectRequestObject,
) (gen.RejectResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	reason := ""
	if req.Body != nil {
		reason = derefStr(req.Body.Reason)
	}
	approval, err := s.approvals.ResolveApproval(
		ctx,
		principal.OrgID,
		principal.Mode,
		deciderOf(principal),
		req.ApprovalId,
		false,
		reason,
		nil,
		false,
	)
	if err != nil {
		return nil, approvalError(err)
	}
	view, err := approvalview.Project(approval)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.Reject200JSONResponse{
		ApprovalResponseJSONResponse: gen.ApprovalResponseJSONResponse{Body: view},
	}, nil
}

// deciderOf is who a request answers an approval as.
func deciderOf(p reqctx.Principal) service.Decider {
	return service.Decider{ActorID: p.ActorID, UserID: p.HumanUserID, Admin: p.OrgAdmin}
}

func approvalError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return apierror.New(apierror.CodeResourceMissing, "No such approval.")
	}
	if errors.Is(err, service.ErrNotAssignee) {
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "This approval is routed to someone else. Only its assignee, its backup once it escalates, or a workspace admin can decide it.")
	}
	var domainErr *ontology.Error
	if errors.As(err, &domainErr) {
		return compileError(domainErr)
	}
	return apierror.Internal(err)
}

// ApproveAll approves several approvals, each checked and bound on its own.
func (s *Server) ApproveAll(ctx context.Context, req gen.ApproveAllRequestObject) (gen.ApproveAllResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	items, err := s.approvals.ApproveAll(ctx, p.OrgID, p.Mode, deciderOf(p), req.Body.Approvals, derefStr(req.Body.Reason))
	if err != nil {
		return nil, approvalError(err)
	}
	results := make([]gen.ApprovalBatchItem, len(items))
	for i, item := range items {
		result := gen.ApprovalBatchItem{ApprovalId: item.ApprovalID, Outcome: gen.ApprovalBatchItemOutcome(item.Outcome)}
		if item.Approval != nil {
			view, err := approvalview.Project(*item.Approval)
			if err != nil {
				return nil, apierror.Internal(err)
			}
			result.Approval = &view
		}
		if item.Message != "" {
			message := item.Message
			result.Message = &message
		}
		results[i] = result
	}
	return gen.ApproveAll200JSONResponse{
		ApprovalBatchResponseJSONResponse: gen.ApprovalBatchResponseJSONResponse{
			Body: gen.ApprovalBatch{Object: gen.ApprovalBatchObjectApprovalBatch, Results: results},
		},
	}, nil
}

// CountApprovals counts the requests waiting on a person, by kind.
func (s *Server) CountApprovals(
	ctx context.Context,
	_ gen.CountApprovalsRequestObject,
) (gen.CountApprovalsResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	count, err := s.approvals.CountPending(ctx, principal.OrgID, principal.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	body := gen.ApprovalCount{Object: gen.ApprovalCountObjectApprovalCount, Pending: count.Total()}
	body.ByKind.Action, body.ByKind.Input, body.ByKind.Decision = count.Action, count.Input, count.Decision
	return gen.CountApprovals200JSONResponse{
		ApprovalCountResponseJSONResponse: gen.ApprovalCountResponseJSONResponse{Body: body},
	}, nil
}

// Answer settles a question with a choice or the person's own words.
func (s *Server) Answer(
	ctx context.Context,
	req gen.AnswerRequestObject,
) (gen.AnswerResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "Pick a choice or write an answer.")
	}
	approval, err := s.approvals.AnswerDecision(ctx, principal.OrgID, principal.Mode, deciderOf(principal), req.ApprovalId,
		shadway.AskAnswer{
			ChoiceID: derefStr(req.Body.ChoiceId), Text: derefStr(req.Body.Text), Note: derefStr(req.Body.Note),
			Channel: shadway.AnswerChannelApp,
		})
	if err != nil {
		return nil, approvalError(err)
	}
	view, err := approvalview.Project(approval)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.Answer200JSONResponse{
		ApprovalResponseJSONResponse: gen.ApprovalResponseJSONResponse{Body: view},
	}, nil
}
