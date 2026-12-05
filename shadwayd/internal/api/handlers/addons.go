package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) ListAddons(ctx context.Context, _ gen.ListAddonsRequestObject) (gen.ListAddonsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.addons == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Add-ons are not available on this deployment.")
	}
	states, err := s.addons.List(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Addon, 0, len(states))
	for _, st := range states {
		data = append(data, addonView(st, p.Mode))
	}
	return gen.ListAddons200JSONResponse{AddonListResponseJSONResponse: gen.AddonListResponseJSONResponse{
		Body: gen.AddonList{Object: gen.AddonListObjectList, Data: data},
	}}, nil
}

func (s *Server) EnableAddon(ctx context.Context, req gen.EnableAddonRequestObject) (gen.EnableAddonResponseObject, error) {
	p, err := s.addonAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.addons.Enable(ctx, p.OrgID, p.Mode, string(req.AddonId))
	if err != nil {
		return nil, addonError(err)
	}
	return gen.EnableAddon200JSONResponse{AddonResponseJSONResponse: gen.AddonResponseJSONResponse{Body: addonView(st, p.Mode)}}, nil
}

func (s *Server) DisableAddon(ctx context.Context, req gen.DisableAddonRequestObject) (gen.DisableAddonResponseObject, error) {
	p, err := s.addonAdmin(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.addons.Disable(ctx, p.OrgID, p.Mode, string(req.AddonId))
	if err != nil {
		return nil, addonError(err)
	}
	return gen.DisableAddon200JSONResponse{AddonResponseJSONResponse: gen.AddonResponseJSONResponse{Body: addonView(st, p.Mode)}}, nil
}

func (s *Server) SetSMSSendingNumber(ctx context.Context, req gen.SetSMSSendingNumberRequestObject) (gen.SetSMSSendingNumberResponseObject, error) {
	p, err := s.addonAdmin(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.PhoneResource == "" {
		return nil, apierror.New(apierror.CodeMissingParameter, "phone_resource is required.").WithParam("phone_resource")
	}
	st, err := s.addons.SetSendingNumber(ctx, p.OrgID, p.Mode, req.Body.PhoneResource)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.").WithParam("phone_resource")
		}
		return nil, addonError(err)
	}
	return gen.SetSMSSendingNumber200JSONResponse{AddonResponseJSONResponse: gen.AddonResponseJSONResponse{Body: addonView(st, p.Mode)}}, nil
}

// addonAdmin requires a signed-in organization admin. Add-ons change what the
// organization can do and spend, so a machine key — which an agent may hold —
// never toggles them.
func (s *Server) addonAdmin(ctx context.Context) (reqctx.Principal, error) {
	p, err := principal(ctx)
	if err != nil {
		return reqctx.Principal{}, err
	}
	if s.addons == nil {
		return reqctx.Principal{}, apierror.New(apierror.CodeCapabilityUnavailable, "Add-ons are not available on this deployment.")
	}
	if p.HumanUserID == "" || !p.BillingAdmin {
		return reqctx.Principal{}, apierror.New(apierror.CodeAuthorityLimitExceeded, "A signed-in organization admin is required to change add-ons.")
	}
	return p, nil
}

func addonError(err error) error {
	switch {
	case errors.Is(err, service.ErrAddonUnknown):
		return apierror.New(apierror.CodeResourceMissing, "No such add-on.")
	case errors.Is(err, service.ErrAddonNotSelfServe):
		return apierror.New(apierror.CodeCapabilityNotEnabled, "This add-on is turned on by Shadway. Contact support to enable it.")
	case errors.Is(err, service.ErrAddonUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "This add-on is not available on this deployment.")
	case errors.Is(err, service.ErrAddonSuspended):
		return apierror.New(apierror.CodeInvalidState, "This add-on is suspended. Contact support to lift the hold.")
	case errors.Is(err, service.ErrAddonNotEnabled):
		return apierror.New(apierror.CodeInvalidState, "Turn on text messages first.")
	case errors.Is(err, service.ErrPhoneNumberNotUsable):
		return apierror.New(apierror.CodeInvalidState, "That phone number is not ready to send texts.").WithParam("phone_resource")
	default:
		return apierror.Internal(err)
	}
}

func addonView(st service.AddonState, mode string) gen.Addon {
	out := gen.Addon{
		Id:            gen.AddonName(st.Name),
		Object:        gen.AddonObjectAddon,
		Status:        gen.AddonStatus(st.Status),
		Available:     st.Available,
		SelfServe:     st.SelfServe,
		Ready:         st.Ready,
		SendingNumber: ptrIfNonEmpty(st.SendingNumber),
		Livemode:      mode == "live",
	}
	if st.Setup != "" {
		setup := gen.AddonSetup(st.Setup)
		out.Setup = &setup
	}
	return out
}
