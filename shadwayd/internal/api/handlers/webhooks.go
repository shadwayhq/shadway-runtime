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

func (s *Server) CreateWebhookEndpoint(ctx context.Context, req gen.CreateWebhookEndpointRequestObject) (gen.CreateWebhookEndpointResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "add webhooks"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	events, err := subscribedToStrings(req.Body.SubscribedEvents)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	created, err := s.webhooks.CreateWebhookEndpoint(ctx, p.OrgID, p.Mode, service.NewWebhookEndpoint{
		URL: req.Body.Url, SubscribedEvents: events, Metadata: derefMetadata(req.Body.Metadata),
	})
	if err != nil {
		return nil, apierror.Internal(err)
	}
	view, err := createdView(created, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateWebhookEndpoint201JSONResponse{WebhookEndpointCreateResponseJSONResponse: gen.WebhookEndpointCreateResponseJSONResponse{Body: view}}, nil
}

func (s *Server) GetWebhookEndpoint(ctx context.Context, req gen.GetWebhookEndpointRequestObject) (gen.GetWebhookEndpointResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	endpoint, err := s.webhooks.WebhookEndpoint(ctx, p.OrgID, p.Mode, req.WebhookEndpointId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such webhook endpoint.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := endpointView(endpoint, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetWebhookEndpoint200JSONResponse{WebhookEndpointResponseJSONResponse: gen.WebhookEndpointResponseJSONResponse{Body: view}}, nil
}

func (s *Server) UpdateWebhookEndpoint(ctx context.Context, req gen.UpdateWebhookEndpointRequestObject) (gen.UpdateWebhookEndpointResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change webhooks"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Provide at least one field to update.")
	}
	update := service.WebhookEndpointUpdate{URL: req.Body.Url, Metadata: derefMetadata(req.Body.Metadata)}
	if req.Body.Status != nil {
		status := string(*req.Body.Status)
		update.Status = &status
	}
	if req.Body.SubscribedEvents != nil {
		events, err := subscribedToStrings(*req.Body.SubscribedEvents)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		update.SubscribedEvents = &events
	}
	endpoint, err := s.webhooks.UpdateWebhookEndpoint(ctx, p.OrgID, p.Mode, req.WebhookEndpointId, update)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such webhook endpoint.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := endpointView(endpoint, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateWebhookEndpoint200JSONResponse{WebhookEndpointResponseJSONResponse: gen.WebhookEndpointResponseJSONResponse{Body: view}}, nil
}

func (s *Server) DeleteWebhookEndpoint(ctx context.Context, req gen.DeleteWebhookEndpointRequestObject) (gen.DeleteWebhookEndpointResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "delete webhooks"); err != nil {
		return nil, err
	}
	if err := s.webhooks.DeleteWebhookEndpoint(ctx, p.OrgID, p.Mode, req.WebhookEndpointId); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such webhook endpoint.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.DeleteWebhookEndpoint204Response{}, nil
}

func (s *Server) RotateWebhookEndpointSecret(ctx context.Context, req gen.RotateWebhookEndpointSecretRequestObject) (gen.RotateWebhookEndpointSecretResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "rotate webhook secrets"); err != nil {
		return nil, err
	}
	rotated, err := s.webhooks.RotateWebhookEndpointSecret(ctx, p.OrgID, p.Mode, req.WebhookEndpointId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such webhook endpoint.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := createdView(rotated, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.RotateWebhookEndpointSecret200JSONResponse{WebhookEndpointCreateResponseJSONResponse: gen.WebhookEndpointCreateResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListWebhookEndpoints(ctx context.Context, req gen.ListWebhookEndpointsRequestObject) (gen.ListWebhookEndpointsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.webhooks.ListWebhookEndpoints(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.WebhookEndpoint, len(page.Endpoints))
	for i, e := range page.Endpoints {
		view, err := endpointView(e, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListWebhookEndpoints200JSONResponse{WebhookEndpointListResponseJSONResponse: gen.WebhookEndpointListResponseJSONResponse{
		Body: gen.WebhookEndpointList{Object: gen.WebhookEndpointListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// createdView renders a create-or-rotate response: the endpoint plus its signing
// secret, which the contract returns exactly once.
func createdView(c service.CreatedWebhookEndpoint, mode string) (gen.WebhookEndpointCreated, error) {
	endpoint, err := endpointView(c.Endpoint, mode)
	if err != nil {
		return gen.WebhookEndpointCreated{}, err
	}
	secret := c.Secret
	return gen.WebhookEndpointCreated{Endpoint: endpoint, Secret: &secret}, nil
}

func endpointView(e storage.WebhookEndpoint, mode string) (gen.WebhookEndpoint, error) {
	meta, err := metadataView(e.Metadata)
	if err != nil {
		return gen.WebhookEndpoint{}, err
	}
	events, err := subscribedFromStrings(e.SubscribedEvents)
	if err != nil {
		return gen.WebhookEndpoint{}, err
	}
	return gen.WebhookEndpoint{
		Id:               e.ID,
		Object:           gen.WebhookEndpointObjectWebhookEndpoint,
		Url:              e.URL,
		SubscribedEvents: events,
		Status:           gen.WebhookEndpointStatus(e.Status),
		Livemode:         mode == "live",
		Metadata:         meta,
		CreatedAt:        e.CreatedAt,
		UpdatedAt:        e.UpdatedAt,
	}, nil
}

// subscribedToStrings flattens the wire's subscribed-events union items — each an
// event type or the literal "*" — to the plain strings storage holds. Every item
// marshals to a JSON string, so we read that back out.
func subscribedToStrings[T json.Marshaler](items []T) ([]string, error) {
	out := make([]string, len(items))
	for i, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, fmt.Errorf("handlers: encode subscribed event: %w", err)
		}
		if err := json.Unmarshal(raw, &out[i]); err != nil {
			return nil, fmt.Errorf("handlers: read subscribed event: %w", err)
		}
	}
	return out, nil
}

// subscribedFromStrings rebuilds the wire union items from stored strings.
func subscribedFromStrings(vals []string) ([]gen.WebhookEndpoint_SubscribedEvents_Item, error) {
	out := make([]gen.WebhookEndpoint_SubscribedEvents_Item, len(vals))
	for i, v := range vals {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("handlers: encode subscribed event: %w", err)
		}
		if err := out[i].UnmarshalJSON(raw); err != nil {
			return nil, fmt.Errorf("handlers: build subscribed event: %w", err)
		}
	}
	return out, nil
}
