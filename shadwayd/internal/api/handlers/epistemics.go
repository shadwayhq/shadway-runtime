package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// GetIssue reads one issue within the caller's organization and mode.
func (s *Server) GetIssue(ctx context.Context, req gen.GetIssueRequestObject) (gen.GetIssueResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	iss, err := s.epistemics.Issue(ctx, p.OrgID, p.Mode, req.IssueId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such issue.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetIssue200JSONResponse{IssueResponseJSONResponse: gen.IssueResponseJSONResponse{
		Body: issueView(iss, p.Mode),
	}}, nil
}

// ListMandateIssues returns a page of one mandate's issues, newest first.
func (s *Server) ListMandateIssues(ctx context.Context, req gen.ListMandateIssuesRequestObject) (gen.ListMandateIssuesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.epistemics.ListMandateIssues(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Issue, len(page.Issues))
	for i, iss := range page.Issues {
		data[i] = issueView(iss, p.Mode)
	}
	return gen.ListMandateIssues200JSONResponse{IssueListResponseJSONResponse: gen.IssueListResponseJSONResponse{
		Body: gen.IssueList{Object: gen.IssueListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// GetAssertion reads one assertion within the caller's organization and mode.
func (s *Server) GetAssertion(ctx context.Context, req gen.GetAssertionRequestObject) (gen.GetAssertionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	a, err := s.epistemics.Assertion(ctx, p.OrgID, p.Mode, req.AssertionId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such assertion.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetAssertion200JSONResponse{AssertionResponseJSONResponse: gen.AssertionResponseJSONResponse{
		Body: assertionView(a, p.Mode),
	}}, nil
}

// ListMandateAssertions returns a page of one mandate's assertions, newest first.
func (s *Server) ListMandateAssertions(ctx context.Context, req gen.ListMandateAssertionsRequestObject) (gen.ListMandateAssertionsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.epistemics.ListMandateAssertions(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Assertion, len(page.Assertions))
	for i, a := range page.Assertions {
		data[i] = assertionView(a, p.Mode)
	}
	return gen.ListMandateAssertions200JSONResponse{AssertionListResponseJSONResponse: gen.AssertionListResponseJSONResponse{
		Body: gen.AssertionList{Object: gen.AssertionListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// GetInformationNeed reads one need within the caller's organization and mode.
func (s *Server) GetInformationNeed(ctx context.Context, req gen.GetInformationNeedRequestObject) (gen.GetInformationNeedResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	need, err := s.epistemics.InformationNeed(ctx, p.OrgID, p.Mode, req.NeedId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such information need.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetInformationNeed200JSONResponse{InformationNeedResponseJSONResponse: gen.InformationNeedResponseJSONResponse{
		Body: needView(need, p.Mode),
	}}, nil
}

// ListMandateInformationNeeds returns a page of one mandate's information needs,
// newest first, optionally narrowed to a single issue.
func (s *Server) ListMandateInformationNeeds(ctx context.Context, req gen.ListMandateInformationNeedsRequestObject) (gen.ListMandateInformationNeedsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var issue string
	if req.Params.Issue != nil {
		issue = string(*req.Params.Issue)
	}
	page, err := s.epistemics.ListMandateInformationNeeds(ctx, p.OrgID, p.Mode, req.MandateId, issue,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.InformationNeed, len(page.Needs))
	for i, need := range page.Needs {
		data[i] = needView(need, p.Mode)
	}
	return gen.ListMandateInformationNeeds200JSONResponse{InformationNeedListResponseJSONResponse: gen.InformationNeedListResponseJSONResponse{
		Body: gen.InformationNeedList{Object: gen.InformationNeedListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func issueView(iss agent.Issue, mode string) gen.Issue {
	return gen.Issue{
		Id:               iss.ID,
		Object:           gen.IssueObjectIssue,
		Mandate:          iss.MandateID,
		Question:         iss.Question,
		Class:            gen.ClaimClass(iss.Class),
		State:            gen.IssueState(iss.State),
		AskedOf:          nilEmpty(iss.AskedOf),
		AskedEvidence:    nilEmpty(iss.AskedEvidenceID),
		AnsweredEvidence: nilEmpty(iss.AnsweredEvidenceID),
		CreatedAt:        iss.CreatedAt.UTC(),
		Livemode:         mode == "live",
	}
}

func assertionView(a agent.Assertion, mode string) gen.Assertion {
	label := a.Security.Normalized()
	return gen.Assertion{
		Id:              a.ID,
		Object:          gen.AssertionObjectAssertion,
		Mandate:         a.MandateID,
		Statement:       a.Statement,
		Class:           gen.ClaimClass(a.Class),
		Kind:            gen.AssertionKind(a.Kind),
		Status:          gen.EpistemicStatus(a.Status),
		Supports:        evidenceIDs(a.Supports),
		Contradicts:     evidenceIDs(a.Contradicts),
		Issue:           nilEmpty(a.IssueID),
		Confidentiality: gen.Confidentiality(label.Confidentiality),
		Readers:         readerList(label.Readers),
		CreatedAt:       a.CreatedAt.UTC(),
		Livemode:        mode == "live",
	}
}

func needView(n agent.InformationNeed, mode string) gen.InformationNeed {
	classes := make([]gen.InformationNeedRequiredClasses, len(n.RequiredClasses))
	for i, c := range n.RequiredClasses {
		classes[i] = gen.InformationNeedRequiredClasses(c)
	}
	domains := make([]string, len(n.Domains))
	for i, d := range n.Domains {
		domains[i] = string(d)
	}
	return gen.InformationNeed{
		Id:              n.ID,
		Object:          gen.InformationNeedObjectInformationNeed,
		Mandate:         n.MandateID,
		Issue:           nilEmpty(n.IssueID),
		Question:        n.Question,
		RequiredClasses: classes,
		Domains:         domains,
		Disconfirming:   n.Disconfirming,
		Status:          gen.NeedStatus(n.Status),
		Rounds:          n.Rounds,
		CreatedAt:       n.CreatedAt.UTC(),
		Livemode:        mode == "live",
	}
}

// nilEmpty maps an empty id to a null field: a nullable reference is absent, not
// the empty string.
func nilEmpty(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// readerList always returns a non-nil slice so an empty reader set serializes
// as [] rather than null, matching the schema's array type.
func readerList(rs []string) []string {
	if rs == nil {
		return []string{}
	}
	return rs
}

func evidenceIDs(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}
