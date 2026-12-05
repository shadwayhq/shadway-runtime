package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) CreateCapability(ctx context.Context, req gen.CreateCapabilityRequestObject) (gen.CreateCapabilityResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	input, err := marshalSchema(req.Body.InputSchema)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	output, err := marshalSchema(req.Body.OutputSchema)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	authorize, err := marshalAuthorize(req.Body.Authorize)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	capability, err := s.capabilities.CreateCapability(ctx, p.OrgID, p.Mode, service.NewCapability{
		Name:         req.Body.Name,
		Description:  req.Body.Description,
		Risk:         derefEnum(req.Body.Risk),
		Effect:       derefEnum(req.Body.Effect),
		InputSchema:  input,
		OutputSchema: output,
		Authorize:    authorize,
		Verify:       derefEnum(req.Body.Verify),
		Idempotency:  derefEnum(req.Body.Idempotency),
		Metadata:     derefMetadata(req.Body.Metadata),
	})
	if err != nil {
		return nil, apierror.Internal(err)
	}
	view, err := capabilityView(capability, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateCapability201JSONResponse{CapabilityResponseJSONResponse: gen.CapabilityResponseJSONResponse{Body: view}}, nil
}

func (s *Server) GetCapability(ctx context.Context, req gen.GetCapabilityRequestObject) (gen.GetCapabilityResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	capability, err := s.capabilities.Capability(ctx, p.OrgID, p.Mode, req.CapabilityId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such capability.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := capabilityView(capability, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetCapability200JSONResponse{CapabilityResponseJSONResponse: gen.CapabilityResponseJSONResponse{Body: view}}, nil
}

func (s *Server) UpdateCapability(ctx context.Context, req gen.UpdateCapabilityRequestObject) (gen.UpdateCapabilityResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Provide at least one field to update.")
	}
	update := service.CapabilityUpdate{
		Description: req.Body.Description,
		Metadata:    derefMetadata(req.Body.Metadata),
	}
	if req.Body.Status != nil {
		status := string(*req.Body.Status)
		update.Status = &status
	}
	capability, err := s.capabilities.UpdateCapability(ctx, p.OrgID, p.Mode, req.CapabilityId, update)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, "No such capability.")
		case errors.Is(err, storage.ErrCapabilityArchived):
			return nil, apierror.New(apierror.CodeInvalidState, "This capability is archived and cannot change.")
		case errors.Is(err, storage.ErrArchiveByCommand):
			return nil, apierror.New(apierror.CodeInvalidParameter, "Archive a capability with the archive command.").WithParam("status")
		}
		return nil, apierror.Internal(err)
	}
	view, err := capabilityView(capability, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateCapability200JSONResponse{CapabilityResponseJSONResponse: gen.CapabilityResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListCapabilities(ctx context.Context, req gen.ListCapabilitiesRequestObject) (gen.ListCapabilitiesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.capabilities.ListCapabilities(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Capability, len(page.Capabilities))
	for i, c := range page.Capabilities {
		view, err := capabilityView(c, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListCapabilities200JSONResponse{CapabilityListResponseJSONResponse: gen.CapabilityListResponseJSONResponse{
		Body: gen.CapabilityList{Object: gen.CapabilityListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func capabilityView(c storage.Capability, mode string) (gen.Capability, error) {
	meta, err := metadataView(c.Metadata)
	if err != nil {
		return gen.Capability{}, err
	}
	input, err := unmarshalSchema(c.InputSchema)
	if err != nil {
		return gen.Capability{}, err
	}
	output, err := unmarshalSchema(c.OutputSchema)
	if err != nil {
		return gen.Capability{}, err
	}
	authorize, err := unmarshalAuthorize(c.Authorize)
	if err != nil {
		return gen.Capability{}, err
	}
	return gen.Capability{
		Id:            c.ID,
		Object:        gen.CapabilityObjectCapability,
		Name:          c.Name,
		Kind:          gen.CapabilityKind(kindOrAction(c.Kind)),
		Description:   c.Description,
		Risk:          gen.CapabilityRisk(c.Risk),
		Effect:        gen.CapabilityEffect(c.Effect),
		InputSchema:   input,
		OutputSchema:  output,
		Authorize:     authorize,
		Verify:        gen.VerificationPolicy(c.Verify),
		Idempotency:   gen.CapabilityIdempotency(c.Idempotency),
		ExecutionMode: gen.CapabilityExecutionMode(c.ExecutionMode),
		Status:        gen.CapabilityStatus(c.Status),
		BuiltIn:       c.BuiltIn,
		Livemode:      mode == "live",
		Metadata:      meta,
		CreatedAt:     c.CreatedAt,
		UpdatedAt:     c.UpdatedAt,
	}, nil
}

// marshalSchema encodes a JSON Schema to the canonical bytes we store. Go sorts
// map keys, so equal schemas encode identically — which is what makes the stored
// schema hash a stable fingerprint.
func marshalSchema(s gen.JSONSchema) ([]byte, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("handlers: encode schema: %w", err)
	}
	return raw, nil
}

func unmarshalSchema(raw []byte) (gen.JSONSchema, error) {
	var s gen.JSONSchema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("handlers: decode schema: %w", err)
	}
	return s, nil
}

// marshalAuthorize encodes the optional authorization mapping. An absent mapping
// stores as the empty object, matching the required-but-possibly-empty wire
// field.
func marshalAuthorize(a *gen.CapabilityAuthorization) ([]byte, error) {
	if a == nil {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, fmt.Errorf("handlers: encode authorize: %w", err)
	}
	return raw, nil
}

func unmarshalAuthorize(raw []byte) (gen.CapabilityAuthorization, error) {
	var a gen.CapabilityAuthorization
	if len(raw) == 0 {
		return a, nil
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return gen.CapabilityAuthorization{}, fmt.Errorf("handlers: decode authorize: %w", err)
	}
	return a, nil
}

// derefEnum flattens an optional string-enum pointer to its string, or "" when
// absent, so the service can apply its own default.
func derefEnum[T ~string](p *T) string {
	if p == nil {
		return ""
	}
	return string(*p)
}
