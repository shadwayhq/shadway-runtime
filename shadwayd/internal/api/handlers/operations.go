package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/needview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListOperations returns one tenant's operations newest first.
func (s *Server) ListOperations(ctx context.Context, req gen.ListOperationsRequestObject) (gen.ListOperationsResponseObject, error) {
	p, err := principal(ctx)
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
	page, err := s.operations.ListOperations(ctx, p.OrgID, p.Mode,
		service.OperationQuery{Statuses: statuses, Mandate: derefStr(req.Params.Mandate)},
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, operationError(err)
	}
	data := make([]gen.Operation, len(page.Operations))
	for i, op := range page.Operations {
		data[i] = operationView(op)
	}
	return gen.ListOperations200JSONResponse{OperationListResponseJSONResponse: gen.OperationListResponseJSONResponse{
		Body: gen.OperationList{Object: gen.OperationListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// GetOperation reads one operation within the caller's organization and mode.
func (s *Server) GetOperation(ctx context.Context, req gen.GetOperationRequestObject) (gen.GetOperationResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	op, err := s.operations.Operation(ctx, p.OrgID, p.Mode, req.OperationId)
	if err != nil {
		return nil, operationError(err)
	}
	return gen.GetOperation200JSONResponse{OperationResponseJSONResponse: gen.OperationResponseJSONResponse{
		Body: operationView(op),
	}}, nil
}

// ListOperationInvocations returns a page of one operation's invocations.
func (s *Server) ListOperationInvocations(ctx context.Context, req gen.ListOperationInvocationsRequestObject) (gen.ListOperationInvocationsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.operations.Invocations(ctx, p.OrgID, p.Mode, req.OperationId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, operationError(err)
	}
	data := make([]gen.OperationInvocation, len(page.Invocations))
	for i, inv := range page.Invocations {
		data[i] = invocationView(inv)
	}
	return gen.ListOperationInvocations200JSONResponse{OperationInvocationListResponseJSONResponse: gen.OperationInvocationListResponseJSONResponse{
		Body: gen.OperationInvocationList{Object: gen.OperationInvocationListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// ListOperationNeeds returns a page of what one operation is waiting on.
func (s *Server) ListOperationNeeds(ctx context.Context, req gen.ListOperationNeedsRequestObject) (gen.ListOperationNeedsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.operations.Needs(ctx, p.OrgID, p.Mode, req.OperationId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, operationError(err)
	}
	data := make([]gen.OperationNeed, len(page.Needs))
	for i, need := range page.Needs {
		data[i] = needview.Project(need, p.Mode)
	}
	return gen.ListOperationNeeds200JSONResponse{OperationNeedListResponseJSONResponse: gen.OperationNeedListResponseJSONResponse{
		Body: gen.OperationNeedList{Object: gen.OperationNeedListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// ListNeeds returns a page of what the workspace's operations are waiting on.
func (s *Server) ListNeeds(ctx context.Context, req gen.ListNeedsRequestObject) (gen.ListNeedsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var f service.NeedFilter
	if req.Params.Status != nil {
		for _, st := range *req.Params.Status {
			f.Statuses = append(f.Statuses, string(st))
		}
	}
	if req.Params.Mandate != nil {
		f.MandateID = *req.Params.Mandate
	}
	page, err := s.operations.WorkspaceNeeds(ctx, p.OrgID, p.Mode, f, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, operationError(err)
	}
	ids := make([]string, len(page.Needs))
	for i, need := range page.Needs {
		ids[i] = need.ID
	}
	var rules map[string]string
	if s.rules != nil {
		if rules, err = s.rules.RulesForNeeds(ctx, p.OrgID, ids); err != nil {
			return nil, apierror.Internal(err)
		}
	}
	data := make([]gen.OperationNeed, len(page.Needs))
	for i, need := range page.Needs {
		data[i] = needview.ProjectWithRule(need, p.Mode, rules[need.ID])
	}
	return gen.ListNeeds200JSONResponse{OperationNeedListResponseJSONResponse: gen.OperationNeedListResponseJSONResponse{
		Body: gen.OperationNeedList{Object: gen.OperationNeedListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// AnswerOperationNeed resolves a pending need so its operation can continue.
func (s *Server) AnswerOperationNeed(ctx context.Context, req gen.AnswerOperationNeedRequestObject) (gen.AnswerOperationNeedResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	var decision map[string]any
	if req.Body.Decision != nil {
		decision = *req.Body.Decision
	}
	need, err := s.operations.AnswerNeed(ctx, p.OrgID, p.Mode, req.NeedId, service.NeedDecision{
		Approve:      req.Body.Approve,
		ActionDigest: derefStr(req.Body.ActionDigest),
		Decision:     decision,
		InputValue:   derefStr(req.Body.InputValue),
		Decider:      deciderOf(p),
	})
	if err != nil {
		return nil, operationError(err)
	}
	return gen.AnswerOperationNeed200JSONResponse{OperationNeedResponseJSONResponse: gen.OperationNeedResponseJSONResponse{
		Body: needview.Project(need, p.Mode),
	}}, nil
}

func operationView(op storage.Operation) gen.Operation {
	return gen.Operation{
		Id:              op.ID,
		Object:          gen.OperationObjectOperation,
		Mandate:         nilEmpty(op.MandateID),
		Agent:           nilEmpty(op.AgentID),
		Kind:            op.Kind,
		Status:          gen.OperationStatus(op.Status),
		Objective:       nilEmpty(op.Objective),
		ProgressSummary: nilEmpty(op.ProgressSummary),
		ErrorCode:       nilEmpty(op.ErrorCode),
		ParentOperation: nilEmpty(op.ParentOperationID),
		CreatedAt:       op.CreatedAt.UTC(),
		UpdatedAt:       op.UpdatedAt.UTC(),
		StartedAt:       nullableTime(op.StartedAt),
		FinishedAt:      nullableTime(op.FinishedAt),
		Livemode:        op.Mode == "live",
	}
}

func invocationView(inv storage.OperationInvocation) gen.OperationInvocation {
	return gen.OperationInvocation{
		Id:             inv.ID,
		Object:         gen.OperationInvocationObjectOperationInvocation,
		Operation:      inv.OperationID,
		Action:         inv.ActionName,
		Status:         gen.OperationInvocationStatus(inv.Status),
		ChildOperation: nilEmpty(inv.ChildOperationID),
		Need:           nilEmpty(inv.NeedID),
		ErrorCode:      nilEmpty(inv.ErrorCode),
		CreatedAt:      inv.CreatedAt.UTC(),
		StartedAt:      nullableTime(inv.StartedAt),
		FinishedAt:     nullableTime(inv.FinishedAt),
		Livemode:       inv.Mode == "live",
	}
}

// nullableTime maps an optional instant to the wire's nullable timestamp: an
// unset instant is JSON null, and a set one is normalized to UTC.
func nullableTime(t *time.Time) *gen.NullableTimestamp {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func operationError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return apierror.New(apierror.CodeResourceMissing, "No such operation.")
	}
	if errors.Is(err, service.ErrNotAssignee) {
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "This request is routed to someone else. Only its assignee, its backup once it escalates, or a workspace admin can answer it.")
	}
	var domainErr *ontology.Error
	if errors.As(err, &domainErr) {
		return compileError(domainErr)
	}
	return apierror.Internal(err)
}
