package handlers

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
)

// ListModels serves every principal in the workspace: members need the catalog
// to pick an agent's model, and nothing in it is secret.
func (s *Server) ListModels(ctx context.Context, _ gen.ListModelsRequestObject) (gen.ListModelsResponseObject, error) {
	p, err := s.modelPolicyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	models, err := s.modelPolicy.Models(ctx, p.OrgID)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Model, 0, len(models))
	for _, m := range models {
		data = append(data, modelView(m))
	}
	return gen.ListModels200JSONResponse{Data: data}, nil
}

func (s *Server) GetModelPolicy(ctx context.Context, _ gen.GetModelPolicyRequestObject) (gen.GetModelPolicyResponseObject, error) {
	p, err := s.modelPolicyPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	policy, err := s.modelPolicy.Policy(ctx, p.OrgID)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetModelPolicy200JSONResponse(modelPolicyView(policy)), nil
}

// UpdateModelPolicy follows the model connection rule: the policy decides who
// pays for inference, so only a human billing admin may change it.
func (s *Server) UpdateModelPolicy(ctx context.Context, req gen.UpdateModelPolicyRequestObject) (gen.UpdateModelPolicyResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if p.HumanUserID == "" || !p.BillingAdmin {
		return nil, modelPolicyError(modelpolicy.ErrPermission)
	}
	if s.modelPolicy == nil {
		return nil, modelPolicyUnavailable()
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	var allowed []string
	if req.Body.AllowedModels != nil {
		// An empty array must stay distinct from null ("every model") so
		// validation can reject it.
		allowed = append([]string{}, (*req.Body.AllowedModels)...)
	}
	policy, err := s.modelPolicy.Update(ctx, modelpolicy.Actor{OrgID: p.OrgID, UserID: p.HumanUserID, CanManage: true}, modelpolicy.Policy{
		DefaultModel: req.Body.DefaultModel, AllowedModels: allowed, CustomerKeysOnly: req.Body.CustomerKeysOnly,
	})
	if err != nil {
		return nil, modelPolicyError(err)
	}
	return gen.UpdateModelPolicy200JSONResponse(modelPolicyView(policy)), nil
}

func (s *Server) modelPolicyPrincipal(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if s.modelPolicy == nil {
		return reqctx.Principal{}, modelPolicyUnavailable()
	}
	return p, nil
}

func modelView(m modelpolicy.Model) gen.Model {
	features := make([]gen.ModelFeatures, 0, len(m.Catalog.Features))
	for _, f := range m.Catalog.Features {
		features = append(features, gen.ModelFeatures(f))
	}
	return gen.Model{
		Id:        m.Catalog.ID,
		Name:      m.Catalog.Name,
		Developer: gen.ModelDeveloper(m.Catalog.Developer),
		Vendor:    gen.ModelVendor(m.Catalog.Vendor),
		Features:  features,
		Legacy:    m.Catalog.Legacy,
		Pricing: gen.ModelPricing{
			Input:        m.Catalog.Pricing.Input,
			Output:       m.Catalog.Pricing.Output,
			CacheRead:    m.Catalog.Pricing.CacheRead,
			CacheWrite5m: m.Catalog.Pricing.CacheWrite5m,
			CacheWrite1h: m.Catalog.Pricing.CacheWrite1h,
		},
		Managed:    m.Managed,
		Allowed:    m.Allowed,
		Default:    m.Default,
		Credential: gen.ModelCredential(m.Credential),
	}
}

func modelPolicyView(p modelpolicy.Policy) gen.ModelPolicy {
	view := gen.ModelPolicy{DefaultModel: p.DefaultModel, CustomerKeysOnly: p.CustomerKeysOnly, UpdatedAt: p.UpdatedAt}
	if p.AllowedModels != nil {
		allowed := append([]string{}, p.AllowedModels...)
		view.AllowedModels = &allowed
	}
	return view
}

// modelNotAllowedError tells the caller how to fix a refused agent model.
func modelNotAllowedError(model string) error {
	return apierror.New(apierror.CodeInvalidParameter,
		fmt.Sprintf("This workspace doesn't allow %s. An admin can allow it in Settings → Models.", model)).WithParam("model")
}

func modelPolicyUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "Model policies are unavailable on this deployment.")
}

func modelPolicyError(err error) error {
	var input *modelpolicy.InputError
	switch {
	case errors.Is(err, modelpolicy.ErrPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with billing-management permission is required.")
	case errors.As(err, &input):
		return apierror.New(apierror.CodeInvalidParameter, input.Message).WithParam(input.Param)
	default:
		return apierror.Internal(err)
	}
}
