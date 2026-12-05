package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelconnections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

func (s *Server) modelConnectionActor(ctx context.Context) (modelconnections.Actor, error) {
	p, err := principal(ctx)
	if err != nil {
		return modelconnections.Actor{}, err
	}
	if p.HumanUserID == "" || !p.BillingAdmin {
		return modelconnections.Actor{}, modelConnectionError(modelconnections.ErrPermission)
	}
	if s.modelConnections == nil {
		return modelconnections.Actor{}, apierror.New(apierror.CodeCapabilityUnavailable, "Customer model connections are unavailable.")
	}
	return modelconnections.Actor{OrgID: p.OrgID, UserID: p.HumanUserID, CanManage: true}, nil
}

func (s *Server) ListModelConnections(ctx context.Context, req gen.ListModelConnectionsRequestObject) (gen.ListModelConnectionsResponseObject, error) {
	actor, err := s.modelConnectionActor(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.modelConnections.List(ctx, actor)
	if err != nil {
		return nil, modelConnectionError(err)
	}
	if after := derefStr(req.Params.After); after != "" {
		at, id, err := cursor.Decode(after)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		start := 0
		for start < len(rows) && (rows[start].CreatedAt.Before(at) || (rows[start].CreatedAt.Equal(at) && rows[start].ID <= id)) {
			start++
		}
		rows = rows[start:]
	}
	limit := resolveLimit(req.Params.Limit)
	more := len(rows) > limit
	var next *string
	if more {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		value := cursor.Encode(last.CreatedAt, last.ID)
		next = &value
	}
	data := make([]gen.ModelConnection, 0, len(rows))
	for _, row := range rows {
		data = append(data, modelConnectionView(row))
	}
	return gen.ListModelConnections200JSONResponse{Data: data, HasMore: more, NextCursor: next}, nil
}

func (s *Server) CreateModelConnection(ctx context.Context, req gen.CreateModelConnectionRequestObject) (gen.CreateModelConnectionResponseObject, error) {
	actor, err := s.modelConnectionActor(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.Credential == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "A model credential is required.")
	}
	row, err := s.modelConnections.Put(ctx, actor, string(req.Body.Vendor), *req.Body.Credential, req.Params.IdempotencyKey)
	if err != nil {
		return nil, modelConnectionError(err)
	}
	return gen.CreateModelConnection200JSONResponse(modelConnectionView(sqlcgen.ListModelConnectionsRow(row))), nil
}

func (s *Server) RotateModelConnection(ctx context.Context, req gen.RotateModelConnectionRequestObject) (gen.RotateModelConnectionResponseObject, error) {
	actor, err := s.modelConnectionActor(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.Credential == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "A model credential is required.")
	}
	row, err := s.modelConnections.Rotate(ctx, actor, req.Id, *req.Body.Credential, req.Params.IdempotencyKey)
	if err != nil {
		return nil, modelConnectionError(err)
	}
	return gen.RotateModelConnection200JSONResponse(modelConnectionView(sqlcgen.ListModelConnectionsRow(row))), nil
}

func (s *Server) RevokeModelConnection(ctx context.Context, req gen.RevokeModelConnectionRequestObject) (gen.RevokeModelConnectionResponseObject, error) {
	actor, err := s.modelConnectionActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.modelConnections.Revoke(ctx, actor, req.Id, req.Params.IdempotencyKey); err != nil {
		return nil, modelConnectionError(err)
	}
	return gen.RevokeModelConnection204Response{}, nil
}

// modelConnectionView takes the list row; a put row has the same columns and
// converts to it, so both paths render one way.
func modelConnectionView(row sqlcgen.ListModelConnectionsRow) gen.ModelConnection {
	return gen.ModelConnection{
		Id: row.ID, Vendor: gen.ModelConnectionVendor(row.Vendor), Version: row.Version, Status: gen.ModelConnectionStatus(row.Status),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		LastUsedAt: row.LastUsedAt, LastErrorAt: row.LastErrorAt, LastError: row.LastError,
	}
}

func modelConnectionError(err error) error {
	switch {
	case errors.Is(err, modelconnections.ErrPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with billing-management permission is required.")
	case errors.Is(err, modelconnections.ErrEntitlement):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Your plan does not permit customer model credentials.")
	case errors.Is(err, modelconnections.ErrInput):
		return apierror.New(apierror.CodeInvalidParameter, "Use a supported model vendor and a valid credential.")
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such model connection.")
	case errors.Is(err, storage.ErrBillingCommandConflict):
		return apierror.New(apierror.CodeIdempotencyKeyReused, "This key was used for a different model connection request.")
	default:
		return apierror.Internal(err)
	}
}
