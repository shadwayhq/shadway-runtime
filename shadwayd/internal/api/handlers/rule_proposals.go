package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxRequested bounds the read behind the requests list. Requests wait on a
// workspace's few admins, so there are never many; the page is cut from it.
const maxRequested = 200

// ListRuleProposals lists the rules people asked an admin to add.
func (s *Server) ListRuleProposals(ctx context.Context, req gen.ListRuleProposalsRequestObject) (gen.ListRuleProposalsResponseObject, error) {
	p, err := s.ruleProposalsPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.ruleProposals.Requested(ctx, p, maxRequested)
	if err != nil {
		return nil, ruleProposalError(err)
	}
	page, more, next, err := pageAfter(rows, func(r storage.RuleProposal) string { return r.ID }, req.Params.Limit, req.Params.After)
	if err != nil {
		return nil, err
	}
	data := make([]gen.RuleProposal, 0, len(page))
	for _, r := range page {
		view, err := ruleproposals.View(r)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data = append(data, view)
	}
	return gen.ListRuleProposals200JSONResponse{RuleProposalListResponseJSONResponse: gen.RuleProposalListResponseJSONResponse{
		Body: gen.RuleProposalList{Object: gen.RuleProposalListObjectList, Data: data, HasMore: more, NextCursor: next},
	}}, nil
}

// AddRuleProposal saves a proposed rule for the workspace. Admin-only.
func (s *Server) AddRuleProposal(ctx context.Context, req gen.AddRuleProposalRequestObject) (gen.AddRuleProposalResponseObject, error) {
	view, err := s.settleRuleProposal(ctx, req.RuleProposalId, s.ruleProposals.Add)
	if err != nil {
		return nil, err
	}
	return gen.AddRuleProposal200JSONResponse{RuleProposalResponseJSONResponse: gen.RuleProposalResponseJSONResponse{Body: view}}, nil
}

// DismissRuleProposal turns a proposed rule down.
func (s *Server) DismissRuleProposal(ctx context.Context, req gen.DismissRuleProposalRequestObject) (gen.DismissRuleProposalResponseObject, error) {
	view, err := s.settleRuleProposal(ctx, req.RuleProposalId, s.ruleProposals.Dismiss)
	if err != nil {
		return nil, err
	}
	return gen.DismissRuleProposal200JSONResponse{RuleProposalResponseJSONResponse: gen.RuleProposalResponseJSONResponse{Body: view}}, nil
}

// RequestRuleProposal asks the workspace's admins to add a proposed rule.
func (s *Server) RequestRuleProposal(ctx context.Context, req gen.RequestRuleProposalRequestObject) (gen.RequestRuleProposalResponseObject, error) {
	view, err := s.settleRuleProposal(ctx, req.RuleProposalId, s.ruleProposals.Request)
	if err != nil {
		return nil, err
	}
	return gen.RequestRuleProposal200JSONResponse{RuleProposalResponseJSONResponse: gen.RuleProposalResponseJSONResponse{Body: view}}, nil
}

func (s *Server) settleRuleProposal(ctx context.Context, id string, settle func(context.Context, reqctx.Principal, string) (storage.RuleProposal, error)) (gen.RuleProposal, error) {
	p, err := s.ruleProposalsPrincipal(ctx)
	if err != nil {
		return gen.RuleProposal{}, err
	}
	row, err := settle(ctx, p, id)
	if err != nil {
		return gen.RuleProposal{}, ruleProposalError(err)
	}
	view, err := ruleproposals.View(row)
	if err != nil {
		return gen.RuleProposal{}, apierror.Internal(err)
	}
	return view, nil
}

func (s *Server) ruleProposalsPrincipal(ctx context.Context) (reqctx.Principal, error) {
	if s.ruleProposals == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Rules from conversations are not set up on this deployment.")
	}
	return principal(ctx)
}

func ruleProposalError(err error) error {
	switch {
	case errors.Is(err, ruleproposals.ErrAdminOnly):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "Only workspace admins can add rules. Ask an admin to add it.")
	case errors.Is(err, ruleproposals.ErrNotYours):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "Only the person this rule was offered to can do that.")
	case errors.Is(err, storage.ErrProposalSettled):
		return apierror.New(apierror.CodeInvalidState, "This rule was already added or turned down.")
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such rule proposal.")
	}
	return rulesError(err)
}
