package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/eventview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) ListWorkspaceEvents(ctx context.Context, req gen.ListWorkspaceEventsRequestObject) (gen.ListWorkspaceEventsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.workspaceEvents == nil {
		return gen.ListWorkspaceEvents200JSONResponse{WorkspaceEventListResponseJSONResponse: gen.WorkspaceEventListResponseJSONResponse{
			Body: gen.WorkspaceEventList{Object: gen.WorkspaceEventListObjectList, Data: []gen.WorkspaceEvent{}},
		}}, nil
	}
	filter := storage.WorkspaceEventFilter{SubjectID: derefStr(req.Params.Subject)}
	if req.Params.Type != nil {
		filter.Type = string(*req.Params.Type)
	}
	page, err := s.workspaceEvents.List(ctx, p.OrgID, p.Mode, filter, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.WorkspaceEvent, len(page.Events))
	for i, e := range page.Events {
		if data[i], err = eventview.ProjectWorkspace(e, p.Mode); err != nil {
			return nil, apierror.Internal(err)
		}
	}
	return gen.ListWorkspaceEvents200JSONResponse{WorkspaceEventListResponseJSONResponse: gen.WorkspaceEventListResponseJSONResponse{
		Body: gen.WorkspaceEventList{Object: gen.WorkspaceEventListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func (s *Server) GetWorkspaceEvent(ctx context.Context, req gen.GetWorkspaceEventRequestObject) (gen.GetWorkspaceEventResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.workspaceEvents == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such workspace event.")
	}
	e, err := s.workspaceEvents.Get(ctx, p.OrgID, p.Mode, req.WorkspaceEventId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such workspace event.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := eventview.ProjectWorkspace(e, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetWorkspaceEvent200JSONResponse{WorkspaceEventResponseJSONResponse: gen.WorkspaceEventResponseJSONResponse{Body: view}}, nil
}
