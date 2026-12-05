package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) GetActor(ctx context.Context, req gen.GetActorRequestObject) (gen.GetActorResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	actor, err := s.actors.Actor(ctx, p.OrgID, p.Mode, req.ActorId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such actor.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := actorView(actor, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetActor200JSONResponse{ActorResponseJSONResponse: gen.ActorResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListActors(ctx context.Context, req gen.ListActorsRequestObject) (gen.ListActorsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.actors.ListActors(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Actor, len(page.Actors))
	for i, a := range page.Actors {
		view, err := actorView(a, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListActors200JSONResponse{ActorListResponseJSONResponse: gen.ActorListResponseJSONResponse{
		Body: gen.ActorList{Object: gen.ActorListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func actorView(a storage.Actor, mode string) (gen.Actor, error) {
	meta, err := metadataView(a.Metadata)
	if err != nil {
		return gen.Actor{}, err
	}
	// The `agent` link belongs to actors of type agent; machine actors — the only
	// kind minted in v1 — have none, so it stays absent rather than null.
	return gen.Actor{
		Id:          a.ID,
		Object:      gen.ActorObjectActor,
		Type:        gen.ActorType(a.Type),
		DisplayName: a.DisplayName,
		Livemode:    mode == "live",
		Metadata:    meta,
		CreatedAt:   a.CreatedAt,
	}, nil
}
