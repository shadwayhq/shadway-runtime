package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/amendmentview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListMandateAutonomyRules lists the rules signed into one mandate.
func (s *Server) ListMandateAutonomyRules(ctx context.Context, req gen.ListMandateAutonomyRulesRequestObject) (gen.ListMandateAutonomyRulesResponseObject, error) {
	p, err := s.autonomyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.autonomy.MandateRules(ctx, p.OrgID, p.Mode, req.MandateId, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, autonomyError(err)
	}
	return gen.ListMandateAutonomyRules200JSONResponse{AutonomyRuleListResponseJSONResponse: gen.AutonomyRuleListResponseJSONResponse{
		Body: autonomyRuleList(page, p.Mode),
	}}, nil
}

// AddMandateAutonomyRule signs a rule into a mandate as an amendment.
func (s *Server) AddMandateAutonomyRule(ctx context.Context, req gen.AddMandateAutonomyRuleRequestObject) (gen.AddMandateAutonomyRuleResponseObject, error) {
	p, err := s.autonomyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	amendment, err := s.autonomy.AddMandateRule(ctx, p.OrgID, p.Mode, p.ActorID, req.MandateId, req.Body.Rule, req.Body.ExpectedVersion, req.Body.Reason)
	if err != nil {
		return nil, autonomyError(err)
	}
	view, err := amendmentview.Project(amendment)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.AddMandateAutonomyRule201JSONResponse{MandateAmendmentResponseJSONResponse: gen.MandateAmendmentResponseJSONResponse{Body: view}}, nil
}

// ListAutonomySuggestions offers rules that would ask less.
func (s *Server) ListAutonomySuggestions(ctx context.Context, req gen.ListAutonomySuggestionsRequestObject) (gen.ListAutonomySuggestionsResponseObject, error) {
	p, err := s.autonomyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.autonomy.Suggestions(ctx, p.OrgID, p.Mode, derefStr(req.Params.Mandate), resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, autonomyError(err)
	}
	data := make([]gen.AutonomySuggestion, len(page.Suggestions))
	for i, sug := range page.Suggestions {
		data[i] = gen.AutonomySuggestion{
			Object: gen.AutonomySuggestionObjectAutonomySuggestion, Action: sug.Action,
			Counterparty: nilEmpty(sug.Counterparty), ValueBand: sug.Band, Approvals: sug.Approvals,
			Sentence: sug.Sentence, Rule: ontology.AutonomySpecView(sug.Rule, sug.Currency), Mandate: nilEmpty(sug.MandateID),
		}
	}
	return gen.ListAutonomySuggestions200JSONResponse{AutonomySuggestionListResponseJSONResponse: gen.AutonomySuggestionListResponseJSONResponse{
		Body: gen.AutonomySuggestionList{
			Object: gen.AutonomySuggestionListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
		},
	}}, nil
}

// CreateAutonomyFeedback records "this should have asked me".
func (s *Server) CreateAutonomyFeedback(ctx context.Context, req gen.CreateAutonomyFeedbackRequestObject) (gen.CreateAutonomyFeedbackResponseObject, error) {
	p, err := s.autonomyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	in := service.FeedbackRequest{
		MandateID: req.Body.Mandate, EventID: req.Body.Event, Note: derefStr(req.Body.Note),
		Apply: req.Body.Apply != nil && *req.Body.Apply,
	}
	if req.Body.ExpectedVersion != nil {
		in.ExpectedVersion = *req.Body.ExpectedVersion
	}
	result, err := s.autonomy.Feedback(ctx, p.OrgID, p.Mode, p.ActorID, in)
	if err != nil {
		return nil, autonomyError(err)
	}
	f := result.Feedback
	view := gen.AutonomyFeedback{
		Id: f.ID, Object: gen.AutonomyFeedbackObjectAutonomyFeedback, Mandate: f.MandateID, Event: f.EventID,
		Action: f.Action, Note: nilEmpty(f.Note), Rule: ontology.AutonomySpecView(f.Rule, ""),
		Preview: autonomyPreviewView(result.Preview), CreatedAt: f.CreatedAt, Livemode: p.Mode == "live",
	}
	if result.Amendment != nil {
		amendment, err := amendmentview.Project(*result.Amendment)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		view.Amendment = &amendment
	}
	return gen.CreateAutonomyFeedback201JSONResponse{AutonomyFeedbackResponseJSONResponse: gen.AutonomyFeedbackResponseJSONResponse{Body: view}}, nil
}

func (s *Server) autonomyPrincipal(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if s.autonomy == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Autonomy rules are unavailable on this deployment.")
	}
	return p, nil
}

func autonomyRuleList(page service.RulePage, mode string) gen.AutonomyRuleList {
	data := make([]gen.AutonomyRule, len(page.Rules))
	for i, r := range page.Rules {
		data[i] = autonomyRuleView(r, mode)
	}
	return gen.AutonomyRuleList{Object: gen.AutonomyRuleListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)}
}

func autonomyRuleView(r service.RuleView, mode string) gen.AutonomyRule {
	spec := ontology.AutonomySpecView(r.Rule, r.Currency)
	recipients := make([]gen.AutonomyRuleRecipients, 0, len(r.Rule.Recipients))
	for _, c := range r.Rule.Recipients {
		recipients = append(recipients, gen.AutonomyRuleRecipients(c))
	}
	contents := make([]gen.AutonomyRuleContentTypes, 0, len(r.Rule.ContentTypes))
	for _, c := range r.Rule.ContentTypes {
		contents = append(contents, gen.AutonomyRuleContentTypes(c))
	}
	return gen.AutonomyRule{
		Id: r.Rule.ID, Object: gen.AutonomyRuleObjectAutonomyRule, Scope: gen.AutonomyRuleScope(r.Scope),
		Mandate: nilEmpty(r.MandateID), Effect: gen.AutonomyRuleEffect(r.Rule.Effect), Action: r.Rule.Action,
		Recipients: recipients, Amount: spec.Amount, ContentTypes: contents, Sentence: r.Sentence, Livemode: mode == "live",
	}
}

func autonomyError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such autonomy rule or mandate.")
	case errors.Is(err, service.ErrInvalidCursor):
		return apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
	}
	return mandateError(err)
}

func autonomyPreviewView(p service.Preview) gen.AutonomyRulePreview {
	covers := p.Covers
	if covers == nil {
		covers = []string{}
	}
	overlaps := p.Overlaps
	if overlaps == nil {
		overlaps = []string{}
	}
	return gen.AutonomyRulePreview{
		Object: gen.AutonomyRulePreviewObjectAutonomyRulePreview, Sentence: p.Sentence,
		Scope: gen.AutonomyRulePreviewScope(p.Scope), Mandate: nilEmpty(p.MandateID),
		Covers: covers, Overlaps: overlaps, Widens: p.Widens,
	}
}
