package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListSources returns the caller's evidence sources, oldest first.
func (s *Server) ListSources(ctx context.Context, req gen.ListSourcesRequestObject) (gen.ListSourcesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.sources.List(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The cursor is not valid.").WithParam("after")
		}
		return nil, sourceError(err)
	}
	data := make([]gen.SourceInstance, len(page.Sources))
	for i, si := range page.Sources {
		data[i] = sourceView(si)
	}
	return gen.ListSources200JSONResponse{SourceInstanceListResponseJSONResponse: gen.SourceInstanceListResponseJSONResponse{
		Body: gen.SourceInstanceList{
			Object: gen.SourceInstanceListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
		},
	}}, nil
}

// GetSource reads one source.
func (s *Server) GetSource(ctx context.Context, req gen.GetSourceRequestObject) (gen.GetSourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	si, err := s.sources.Get(ctx, p.OrgID, p.Mode, req.SourceId)
	if err != nil {
		return nil, sourceError(err)
	}
	return gen.GetSource200JSONResponse{SourceInstanceResponseJSONResponse: gen.SourceInstanceResponseJSONResponse{
		Body: sourceView(si),
	}}, nil
}

// UpdateSource applies an operator change to a source's status or ceiling.
func (s *Server) UpdateSource(ctx context.Context, req gen.UpdateSourceRequestObject) (gen.UpdateSourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A JSON body is required.")
	}
	var status source.Status
	if req.Body.Status != nil {
		status = source.Status(*req.Body.Status)
	}
	var scope *source.Scope
	if req.Body.Scope != nil {
		sc := scopeFromWire(*req.Body.Scope)
		scope = &sc
	}
	si, err := s.sources.Update(ctx, p.OrgID, p.Mode, req.SourceId, status, scope)
	if err != nil {
		return nil, sourceError(err)
	}
	return gen.UpdateSource200JSONResponse{SourceInstanceResponseJSONResponse: gen.SourceInstanceResponseJSONResponse{
		Body: sourceView(si),
	}}, nil
}

func sourceError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, sourcecatalog.ErrUnknownSource):
		return apierror.New(apierror.CodeResourceMissing, "No such source.")
	case errors.Is(err, sourcecatalog.ErrRequiresAction):
		return apierror.New(apierror.CodeInvalidRequest,
			"The source needs its connection repaired before it can be enabled.").WithParam("status")
	default:
		return apierror.Internal(err)
	}
}

func sourceView(si storage.SourceInstance) gen.SourceInstance {
	inst := si.Instance
	domains := make([]string, len(inst.Descriptor.Domains))
	for i, d := range inst.Descriptor.Domains {
		domains[i] = string(d)
	}
	v := gen.SourceInstance{
		Id:          inst.ID,
		Object:      gen.Source,
		Kind:        gen.SourceKind(inst.Kind),
		Status:      gen.SourceStatus(inst.Status),
		Scope:       scopeToWire(inst.Scope),
		DisplayName: inst.DisplayName,
		Domains:     domains,
		Searchable:  inst.Descriptor.Modes.Search,
		CreatedAt:   inst.CreatedAt.UTC(),
		Livemode:    si.Mode == "live",
	}
	if inst.ConnectionID != "" {
		connection := inst.ConnectionID
		v.Connection = &connection
	}
	if !inst.LastVerifiedAt.IsZero() {
		verified := inst.LastVerifiedAt.UTC()
		v.LastVerifiedAt = &verified
	}
	return v
}

func scopeToWire(sc source.Scope) gen.SourceScope {
	var out gen.SourceScope
	if len(sc.Include) > 0 {
		include := sc.Include
		out.Include = &include
	}
	if len(sc.Exclude) > 0 {
		exclude := sc.Exclude
		out.Exclude = &exclude
	}
	return out
}

func scopeFromWire(sc gen.SourceScope) source.Scope {
	var out source.Scope
	if sc.Include != nil {
		out.Include = *sc.Include
	}
	if sc.Exclude != nil {
		out.Exclude = *sc.Exclude
	}
	return out
}
