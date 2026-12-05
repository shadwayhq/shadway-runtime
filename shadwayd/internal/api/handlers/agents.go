package handlers

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) CreateAgent(ctx context.Context, req gen.CreateAgentRequestObject) (gen.CreateAgentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	agent, err := s.agents.CreateAgent(ctx, p.OrgID, p.Mode, service.NewAgent{
		Name:             req.Body.Name,
		Model:            req.Body.Model,
		Instructions:     derefStr(req.Body.Instructions),
		Capabilities:     derefSlice(req.Body.Capabilities),
		CapabilityConfig: capabilityConfigFromWire(req.Body.CapabilityConfig),
		Metadata:         derefMetadata(req.Body.Metadata),
		Kind:             stringOrDefault(req.Body.Kind, "reusable"),
		Visibility:       stringOrDefault(req.Body.Visibility, "directory"),
		ManagedBy:        stringOrDefault(req.Body.ManagedBy, "user"),
	})
	if err != nil {
		switch {
		case errors.Is(err, service.ErrModelUnsupported):
			return nil, apierror.New(apierror.CodeModelUnsupported, "The agent's model is not supported.").WithParam("model")
		case errors.Is(err, service.ErrModelNotAllowed):
			return nil, modelNotAllowedError(req.Body.Model)
		case errors.Is(err, service.ErrInvalidCapabilityConfig):
			return nil, apierror.New(apierror.CodeInvalidRequest, err.Error()).WithParam("capability_config")
		case errors.Is(err, service.ErrInvalidAgentClassification):
			return nil, apierror.New(apierror.CodeInvalidRequest, err.Error()).WithParam("kind")
		default:
			return nil, apierror.Internal(err)
		}
	}
	view, err := s.agentViewWithStatus(ctx, agent, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateAgent201JSONResponse{AgentResponseJSONResponse: gen.AgentResponseJSONResponse{Body: view}}, nil
}

func (s *Server) GetAgent(ctx context.Context, req gen.GetAgentRequestObject) (gen.GetAgentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	agent, err := s.agents.Agent(ctx, p.OrgID, p.Mode, req.AgentId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such agent.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := s.agentViewWithStatus(ctx, agent, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetAgent200JSONResponse{AgentResponseJSONResponse: gen.AgentResponseJSONResponse{Body: view}}, nil
}

func (s *Server) UpdateAgent(ctx context.Context, req gen.UpdateAgentRequestObject) (gen.UpdateAgentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "Provide at least one field to update.")
	}
	update := service.AgentUpdate{
		Name:         req.Body.Name,
		Model:        req.Body.Model,
		Instructions: req.Body.Instructions,
		Capabilities: req.Body.Capabilities,
		Metadata:     derefMetadata(req.Body.Metadata),
	}
	if req.Body.CapabilityConfig != nil {
		config := capabilityConfigFromWire(req.Body.CapabilityConfig)
		update.CapabilityConfig = &config
	}
	if req.Body.Status != nil {
		status := string(*req.Body.Status)
		update.Status = &status
	}
	agent, err := s.agents.UpdateAgent(ctx, p.OrgID, p.Mode, req.AgentId, update)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, "No such agent.")
		case errors.Is(err, service.ErrModelUnsupported):
			return nil, apierror.New(apierror.CodeModelUnsupported, "The agent's model is not supported.").WithParam("model")
		case errors.Is(err, service.ErrModelNotAllowed):
			return nil, modelNotAllowedError(derefStr(req.Body.Model))
		case errors.Is(err, service.ErrInvalidCapabilityConfig):
			return nil, apierror.New(apierror.CodeInvalidRequest, err.Error()).WithParam("capability_config")
		case errors.Is(err, service.ErrManagedAgentImmutable):
			return nil, apierror.New(apierror.CodeInvalidRequest, "Composer-managed ad-hoc agents cannot be edited; amend the mandate or create a new agent.")
		default:
			return nil, apierror.Internal(err)
		}
	}
	view, err := s.agentViewWithStatus(ctx, agent, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateAgent200JSONResponse{AgentResponseJSONResponse: gen.AgentResponseJSONResponse{Body: view}}, nil
}

func (s *Server) ListAgents(ctx context.Context, req gen.ListAgentsRequestObject) (gen.ListAgentsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.agents.ListAgents(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Agent, len(page.Agents))
	for i, a := range page.Agents {
		view, err := agentView(a, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListAgents200JSONResponse{AgentListResponseJSONResponse: gen.AgentListResponseJSONResponse{
		Body: gen.AgentList{Object: gen.AgentListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// agentViewWithStatus renders one agent including its computed per-capability
// status. Single-agent responses (create, get, update) carry status; the list
// omits it to avoid a status computation per row.
func (s *Server) agentViewWithStatus(ctx context.Context, a storage.Agent, orgID, mode string) (gen.Agent, error) {
	view, err := agentView(a, mode)
	if err != nil {
		return gen.Agent{}, err
	}
	statuses, err := s.agents.CapabilityStatuses(ctx, orgID, mode, a)
	if err != nil {
		return gen.Agent{}, err
	}
	view.CapabilityStatus = capabilityStatusToWire(statuses)
	return view, nil
}

func agentView(a storage.Agent, mode string) (gen.Agent, error) {
	meta, err := metadataView(a.Metadata)
	if err != nil {
		return gen.Agent{}, err
	}
	config, err := capabilityConfigToWire(a.CapabilityConfig)
	if err != nil {
		return gen.Agent{}, err
	}
	return gen.Agent{
		Id:               a.ID,
		Object:           gen.AgentObjectAgent,
		Name:             a.Name,
		Model:            a.Model,
		Instructions:     a.Instructions,
		Capabilities:     a.Capabilities,
		CapabilityConfig: config,
		Status:           gen.AgentStatus(a.Status),
		Kind:             gen.AgentKind(a.Kind),
		Visibility:       gen.AgentVisibility(a.Visibility),
		ManagedBy:        gen.AgentManagedBy(a.ManagedBy),
		Actor:            a.ActorID,
		Livemode:         mode == "live",
		Metadata:         meta,
		CreatedAt:        a.CreatedAt,
		UpdatedAt:        a.UpdatedAt,
	}, nil
}

func stringOrDefault[T ~string](value *T, fallback string) string {
	if value == nil {
		return fallback
	}
	return string(*value)
}

// capabilityConfigFromWire converts the wire config map to the service shape.
func capabilityConfigFromWire(m *gen.AgentCapabilityConfigMap) map[string]service.AgentCapabilityConfig {
	if m == nil || len(*m) == 0 {
		return nil
	}
	out := make(map[string]service.AgentCapabilityConfig, len(*m))
	for name, c := range *m {
		out[name] = service.AgentCapabilityConfig{
			Country:  derefStr(c.Country),
			AreaCode: derefStr(c.AreaCode),
			Resource: derefStr(c.Resource),
			Model:    derefStr(c.Model),
		}
	}
	return out
}

// capabilityConfigToWire decodes the stored config JSON to the wire map, or nil
// when the agent carries no configuration (stored '{}').
func capabilityConfigToWire(raw []byte) (*gen.AgentCapabilityConfigMap, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m gen.AgentCapabilityConfigMap
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if len(m) == 0 {
		return nil, nil
	}
	return &m, nil
}

// capabilityStatusToWire converts the computed readiness map to the wire map, or
// nil when nothing was computed.
func capabilityStatusToWire(statuses map[string]service.CapabilityReadiness) *gen.AgentCapabilityStatusMap {
	if len(statuses) == 0 {
		return nil
	}
	out := make(gen.AgentCapabilityStatusMap, len(statuses))
	for name, r := range statuses {
		entry := gen.AgentCapabilityStatus{Status: gen.AgentCapabilityReadiness(r.Status)}
		if r.Number != "" {
			entry.Number = ptr(r.Number)
		}
		if r.Resource != "" {
			entry.Resource = ptr(r.Resource)
		}
		if r.Detail != "" {
			entry.Detail = ptr(r.Detail)
		}
		out[name] = entry
	}
	return &out
}

// ptr returns a pointer to v — for the optional wire fields.
func ptr[T any](v T) *T { return &v }
