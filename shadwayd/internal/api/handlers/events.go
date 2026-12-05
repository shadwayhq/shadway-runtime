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

func (s *Server) GetEvent(ctx context.Context, req gen.GetEventRequestObject) (gen.GetEventResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	event, err := s.events.Event(ctx, p.OrgID, p.Mode, req.EventId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such event.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := eventview.Project(event, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetEvent200JSONResponse{EventResponseJSONResponse: gen.EventResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListEvents(ctx context.Context, req gen.ListEventsRequestObject) (gen.ListEventsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.events.ListEvents(ctx, p.OrgID, p.Mode, eventQuery(req.Params),
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Event, len(page.Events))
	for i, e := range page.Events {
		view, err := eventview.Project(e, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListEvents200JSONResponse{EventListResponseJSONResponse: gen.EventListResponseJSONResponse{
		Body: gen.EventList{Object: gen.EventListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// eventQuery reads the optional type[] and mandate filters off the query params.
func eventQuery(params gen.ListEventsParams) service.EventQuery {
	var q service.EventQuery
	if params.Type != nil {
		q.Types = make([]string, len(*params.Type))
		for i, t := range *params.Type {
			q.Types[i] = string(t)
		}
	}
	q.Mandate = derefStr(params.Mandate)
	return q
}
