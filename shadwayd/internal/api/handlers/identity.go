package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/oapi-codegen/runtime/types"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	defaultListLimit = 20
	maxListLimit     = 100
	// apiDateLayout is the date form the contract uses for API versions:
	// year-month-day, no time.
	apiDateLayout = "2006-01-02"
)

func (s *Server) GetOrganization(ctx context.Context, _ gen.GetOrganizationRequestObject) (gen.GetOrganizationResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	org, err := s.identity.Organization(ctx, p.OrgID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such organization.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := orgView(org)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetOrganization200JSONResponse{OrganizationResponseJSONResponse: gen.OrganizationResponseJSONResponse{Body: view}}, nil
}

func (s *Server) UpdateOrganization(ctx context.Context, req gen.UpdateOrganizationRequestObject) (gen.UpdateOrganizationResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "rename the workspace"); err != nil {
		return nil, err
	}
	if req.Body == nil || (req.Body.Name == nil && req.Body.DefaultApiVersion == nil && req.Body.Metadata == nil) {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Provide at least one field to update.")
	}
	update := service.OrgUpdate{Name: req.Body.Name, Metadata: derefMetadata(req.Body.Metadata)}
	if req.Body.DefaultApiVersion != nil {
		v := req.Body.DefaultApiVersion.Format(apiDateLayout)
		update.DefaultAPIVersion = &v
	}
	org, err := s.identity.UpdateOrganization(ctx, p.Mode, p.OrgID, update)
	if err != nil {
		if errors.Is(err, service.ErrLiveModeRequired) {
			return nil, apierror.New(apierror.CodeLivemodeMismatch, "A test-mode key cannot update organization-wide settings.")
		}
		if errors.Is(err, service.ErrUnsupportedAPIVersion) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "This API version is not supported.").WithParam("default_api_version")
		}
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such organization.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := orgView(org)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateOrganization200JSONResponse{OrganizationResponseJSONResponse: gen.OrganizationResponseJSONResponse{Body: view}}, nil
}

func (s *Server) CreateApiKey(ctx context.Context, req gen.CreateApiKeyRequestObject) (gen.CreateApiKeyResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	created, err := s.identity.CreateApiKey(ctx, p.Mode, p.OrgID, service.NewKey{
		Name:     req.Body.Name,
		Livemode: req.Body.Livemode,
		Metadata: derefMetadata(req.Body.Metadata),
	})
	if err != nil {
		if errors.Is(err, service.ErrLiveModeRequired) {
			return nil, apierror.New(apierror.CodeLivemodeMismatch, "A test-mode key cannot create live-mode keys.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := apiKeyView(created.Key)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	secret := created.Secret
	return gen.CreateApiKey201JSONResponse{ApiKeyCreateResponseJSONResponse: gen.ApiKeyCreateResponseJSONResponse{
		Body: gen.ApiKeyCreated{ApiKey: view, Secret: &secret},
	}}, nil
}

func (s *Server) ListApiKeys(ctx context.Context, req gen.ListApiKeysRequestObject) (gen.ListApiKeysResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	after := ""
	if req.Params.After != nil {
		after = *req.Params.After
	}
	page, err := s.identity.ListApiKeys(ctx, p.Mode, p.OrgID, resolveLimit(req.Params.Limit), after)
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.ApiKey, len(page.Keys))
	for i, k := range page.Keys {
		view, err := apiKeyView(k)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	var next *string
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	return gen.ListApiKeys200JSONResponse{ApiKeyListResponseJSONResponse: gen.ApiKeyListResponseJSONResponse{
		Body: gen.ApiKeyList{Object: gen.ApiKeyListObjectList, Data: data, HasMore: page.HasMore, NextCursor: next},
	}}, nil
}

func (s *Server) RevokeApiKey(ctx context.Context, req gen.RevokeApiKeyRequestObject) (gen.RevokeApiKeyResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	reason := ""
	if req.Body != nil && req.Body.Reason != nil {
		reason = *req.Body.Reason
	}
	key, err := s.identity.RevokeApiKey(ctx, p.Mode, p.OrgID, req.ApiKeyId, reason)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such API key.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := apiKeyView(key)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.RevokeApiKey200JSONResponse{ApiKeyResponseJSONResponse: gen.ApiKeyResponseJSONResponse{Body: view}}, nil
}

// resolveLimit turns the optional limit query into a concrete page size, filling
// the contract's default when absent and clamping to its bounds so a caller can
// never ask for an unbounded page.
func resolveLimit(limit *gen.Limit) int {
	if limit == nil {
		return defaultListLimit
	}
	n := *limit
	if n < 1 {
		return 1
	}
	if n > maxListLimit {
		return maxListLimit
	}
	return n
}

func orgView(o storage.Organization) (gen.Organization, error) {
	meta, err := metadataView(o.Metadata)
	if err != nil {
		return gen.Organization{}, err
	}
	date, err := time.Parse(apiDateLayout, o.DefaultAPIVersion)
	if err != nil {
		return gen.Organization{}, fmt.Errorf("handlers: stored default_api_version %q is not a date: %w", o.DefaultAPIVersion, err)
	}
	return gen.Organization{
		Id:                o.ID,
		Object:            gen.OrganizationObjectOrganization,
		Name:              o.Name,
		DefaultApiVersion: types.Date{Time: date},
		CreatedAt:         o.CreatedAt,
		Metadata:          meta,
	}, nil
}

func apiKeyView(k storage.ApiKey) (gen.ApiKey, error) {
	meta, err := metadataView(k.Metadata)
	if err != nil {
		return gen.ApiKey{}, err
	}
	return gen.ApiKey{
		Id:         k.ID,
		Object:     gen.ApiKeyObjectApiKey,
		Name:       k.Name,
		Last4:      k.Last4,
		Livemode:   k.Mode == "live",
		Status:     gen.ApiKeyStatus(k.Status),
		Metadata:   meta,
		CreatedAt:  k.CreatedAt,
		LastUsedAt: k.LastUsedAt,
		RevokedAt:  k.RevokedAt,
	}, nil
}

// metadataView decodes stored metadata JSON into the wire map. The field is a
// required object, so an absent or empty value reads back as {}, never null.
func metadataView(raw []byte) (gen.Metadata, error) {
	m := gen.Metadata{}
	if len(raw) == 0 {
		return m, nil
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("handlers: decode metadata: %w", err)
	}
	return m, nil
}

func derefMetadata(m *gen.Metadata) map[string]string {
	if m == nil {
		return nil
	}
	return *m
}
