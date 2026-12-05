package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// GetFact reads one fact within the caller's organization and mode.
func (s *Server) GetFact(ctx context.Context, req gen.GetFactRequestObject) (gen.GetFactResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	fact, err := s.facts.Fact(ctx, p.OrgID, p.Mode, req.FactId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such fact.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetFact200JSONResponse{FactResponseJSONResponse: gen.FactResponseJSONResponse{
		Body: factView(fact, p.Mode),
	}}, nil
}

// ListMandateFacts returns a page of one mandate's current facts, newest first.
func (s *Server) ListMandateFacts(ctx context.Context, req gen.ListMandateFactsRequestObject) (gen.ListMandateFactsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.facts.ListMandateFacts(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Fact, len(page.Facts))
	for i, f := range page.Facts {
		data[i] = factView(f, p.Mode)
	}
	return gen.ListMandateFacts200JSONResponse{FactListResponseJSONResponse: gen.FactListResponseJSONResponse{
		Body: gen.FactList{Object: gen.FactListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// factView projects a stored fact into its public shape: the believed value
// decoded from its stored JSON, its epistemic status and provenance, and its
// freshness bound. The internal supersession pointer never appears — the list
// already returns only current facts.
func factView(f storage.Fact, mode string) gen.Fact {
	var value any
	if len(f.Value) > 0 {
		_ = json.Unmarshal(f.Value, &value)
	}
	var validUntil *time.Time
	if f.ValidUntil != nil {
		u := f.ValidUntil.UTC()
		validUntil = &u
	}
	return gen.Fact{
		Id:         f.ID,
		Object:     gen.FactObjectFact,
		Mandate:    f.MandateID,
		Key:        f.Key,
		Value:      value,
		Status:     gen.FactStatus(f.Status),
		Source:     gen.FactSource{Kind: gen.FactSourceKind(f.SourceKind), Ref: f.SourceRef},
		ObservedAt: f.ObservedAt.UTC(),
		ValidUntil: validUntil,
		CreatedAt:  f.CreatedAt.UTC(),
		Livemode:   mode == "live",
		Metadata:   gen.Metadata{},
	}
}
