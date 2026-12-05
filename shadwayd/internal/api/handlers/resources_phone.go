package handlers

import (
	"context"
	"errors"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) CreatePhoneResource(ctx context.Context, req gen.CreatePhoneResourceRequestObject) (gen.CreatePhoneResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "The phone capability is not enabled on this deployment.")
	}
	if err := s.chargeable(ctx, p.OrgID, p.Mode); err != nil {
		return nil, err
	}
	var purchase service.PhoneNumberPurchase
	if req.Body != nil {
		if c := derefStr(req.Body.Country); c != "" && c != "US" {
			return nil, apierror.New(apierror.CodeInvalidParameter, "Only US numbers are available.").WithParam("country")
		}
		purchase = service.PhoneNumberPurchase{
			AreaCode: derefStr(req.Body.AreaCode), E164: derefStr(req.Body.E164), DisplayName: derefStr(req.Body.DisplayName),
		}
	}
	pn, err := s.phoneResources.Buy(ctx, p.OrgID, p.Mode, purchase)
	if err != nil {
		switch {
		case errors.Is(err, phonebind.ErrQuotaExceeded):
			return nil, apierror.New(apierror.CodeConflict, "The phone number quota for this account has been reached.")
		case errors.Is(err, phonebind.ErrNumberTaken):
			return nil, apierror.New(apierror.CodeConflict, "That number was just taken. Pick another.").WithParam("e164")
		case errors.Is(err, phonebind.ErrNumberInvalid):
			return nil, apierror.New(apierror.CodeInvalidParameter, numberInvalidMessage(err)).WithParam("display_name")
		}
		return nil, apierror.Internal(err)
	}
	return gen.CreatePhoneResource201JSONResponse{PhoneResourceResponseJSONResponse: gen.PhoneResourceResponseJSONResponse{Body: phoneResourceView(pn, p.Mode)}}, nil
}

func (s *Server) GetPhoneResource(ctx context.Context, req gen.GetPhoneResourceRequestObject) (gen.GetPhoneResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
	}
	pn, err := s.phoneResources.Get(ctx, p.OrgID, p.Mode, req.PhoneResourceId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetPhoneResource200JSONResponse{PhoneResourceResponseJSONResponse: gen.PhoneResourceResponseJSONResponse{Body: phoneResourceView(pn, p.Mode)}}, nil
}

func (s *Server) ListPhoneResources(ctx context.Context, req gen.ListPhoneResourcesRequestObject) (gen.ListPhoneResourcesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		// A deployment without the phone provider simply has no numbers.
		return gen.ListPhoneResources200JSONResponse{PhoneResourceListResponseJSONResponse: gen.PhoneResourceListResponseJSONResponse{
			Body: gen.PhoneResourceList{Object: gen.PhoneResourceListObjectList, Data: []gen.PhoneResource{}, HasMore: false, NextCursor: nil},
		}}, nil
	}
	page, err := s.phoneResources.List(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.PhoneResource, len(page.Numbers))
	for i, pn := range page.Numbers {
		data[i] = phoneResourceView(pn, p.Mode)
	}
	return gen.ListPhoneResources200JSONResponse{PhoneResourceListResponseJSONResponse: gen.PhoneResourceListResponseJSONResponse{
		Body: gen.PhoneResourceList{Object: gen.PhoneResourceListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func (s *Server) ReleasePhoneResource(ctx context.Context, req gen.ReleasePhoneResourceRequestObject) (gen.ReleasePhoneResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
	}
	pn, err := s.phoneResources.Release(ctx, p.OrgID, p.Mode, req.PhoneResourceId)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
		case errors.Is(err, phonebind.ErrInUse):
			return nil, apierror.New(apierror.CodeConflict, "The number is assigned or in use; remove it from its agent first.")
		default:
			return nil, apierror.Internal(err)
		}
	}
	return gen.ReleasePhoneResource200JSONResponse{PhoneResourceResponseJSONResponse: gen.PhoneResourceResponseJSONResponse{Body: phoneResourceView(pn, p.Mode)}}, nil
}

// SearchPhoneNumbers lists numbers for sale now.
func (s *Server) SearchPhoneNumbers(ctx context.Context, req gen.SearchPhoneNumbersRequestObject) (gen.SearchPhoneNumbersResponseObject, error) {
	if _, err := principal(ctx); err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "The phone capability is not enabled on this deployment.")
	}
	kind := "local"
	if req.Params.Type != nil {
		kind = string(*req.Params.Type)
	}
	offers, err := s.phoneResources.Search(ctx, derefStr(req.Params.AreaCode), derefStr(req.Params.Locality), kind)
	if err != nil {
		if errors.Is(err, service.ErrPhoneShopUnavailable) {
			return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Number search isn't available on this deployment.")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.PhoneNumberOffer, len(offers))
	for i, o := range offers {
		data[i] = gen.PhoneNumberOffer{Number: o.E164, Locality: o.Locality, Region: o.Region, Type: gen.PhoneNumberOfferType(o.Type)}
	}
	return gen.SearchPhoneNumbers200JSONResponse{PhoneNumberOfferListResponseJSONResponse: gen.PhoneNumberOfferListResponseJSONResponse{
		Body: gen.PhoneNumberOfferList{Object: gen.PhoneNumberOffers, Data: data},
	}}, nil
}

// UpdatePhoneResource changes a number's profile.
func (s *Server) UpdatePhoneResource(ctx context.Context, req gen.UpdatePhoneResourceRequestObject) (gen.UpdatePhoneResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change phone numbers"); err != nil {
		return nil, err
	}
	if s.phoneResources == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "Send at least one change.")
	}
	change := service.PhoneNumberChange{DisplayName: req.Body.DisplayName, Greeting: req.Body.Greeting}
	if req.Body.Default != nil {
		on := bool(*req.Body.Default)
		change.Default = &on
	}
	if req.Body.InboundMode != nil {
		mode := string(*req.Body.InboundMode)
		change.InboundMode = &mode
	}
	pn, err := s.phoneResources.Update(ctx, p.OrgID, p.Mode, req.PhoneResourceId, change)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, "No such phone number.")
		case errors.Is(err, phonebind.ErrNumberInvalid):
			return nil, apierror.New(apierror.CodeInvalidParameter, numberInvalidMessage(err))
		case errors.Is(err, service.ErrPhoneShopUnavailable):
			return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Number settings aren't available on this deployment.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.UpdatePhoneResource200JSONResponse{PhoneResourceResponseJSONResponse: gen.PhoneResourceResponseJSONResponse{Body: phoneResourceView(pn, p.Mode)}}, nil
}

// numberInvalidMessage turns a refused number change into the sentence a
// person reads.
func numberInvalidMessage(err error) string {
	msg := err.Error()
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		msg = msg[i+2:]
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

// phoneResourceView projects a pool row into the public resource, mapping the
// internal assignment states onto the public lifecycle. The internal in-flight
// states (assigning, unassigning, draining) read as their nearest stable public
// state, so a consumer never sees plumbing.
func phoneResourceView(pn storage.PhoneNumber, mode string) gen.PhoneResource {
	return gen.PhoneResource{
		Id:        pn.ID,
		Object:    gen.PhoneResourceObjectPhoneResource,
		Number:    pn.E164,
		Status:    gen.PhoneResourceStatus(publicPhoneStatus(pn.AssignmentStatus)),
		Agent:     ptrIfNonEmpty(pn.AssignedAgentID),
		Livemode:  mode == "live",
		CreatedAt: pn.CreatedAt,
		UpdatedAt: pn.UpdatedAt,

		DisplayName:       pn.DisplayName,
		DisplayNameStatus: gen.PhoneResourceDisplayNameStatus(orDefault(pn.DisplayNameStatus, storage.DisplayNameNone)),
		Default:           pn.IsDefault,
		InboundMode:       gen.PhoneResourceInboundMode(orDefault(pn.InboundMode, storage.InboundAnswer)),
		Greeting:          pn.Greeting,
		Type:              gen.PhoneResourceType(orDefault(pn.NumberType, "local")),
		Locality:          pn.Locality,
		Region:            pn.Region,
	}
}

func orDefault(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// publicPhoneStatus collapses the internal assignment state machine onto the
// public lifecycle the contract exposes.
func publicPhoneStatus(assignmentStatus string) string {
	switch assignmentStatus {
	case storage.PhoneAvailable:
		return "available"
	case storage.PhoneAssigning, storage.PhoneAssigned, storage.PhoneDraining:
		// Held by an agent (or draining out of one but still serving its mandates).
		return "assigned"
	case storage.PhoneUnassigning, storage.PhoneQuarantined:
		// In transit back to the pool: not usable yet, not assigned.
		return "provisioning"
	case storage.PhoneReleased:
		return "released"
	case storage.PhoneProvisioning:
		return "provisioning"
	default:
		return "failed"
	}
}

// chargeable refuses a live-mode purchase until the organization can pay for
// it. A number is billed monthly from the moment it is ordered, so the card
// has to exist before the carrier is asked for one. Test mode and
// deployments without billing charge nothing and skip the check.
func (s *Server) chargeable(ctx context.Context, orgID, mode string) error {
	if mode != "live" || s.billing == nil {
		return nil
	}
	err := s.billing.PurchaseReady(ctx, orgID)
	switch {
	case err == nil, errors.Is(err, service.ErrBillingUnavailable):
		return nil
	case errors.Is(err, service.ErrPaymentMethodRequired):
		return apierror.New(apierror.CodePaymentRequired, "Add a card before buying a phone number.")
	case errors.Is(err, service.ErrPaymentPastDue):
		return apierror.New(apierror.CodePaymentRequired, "Pay the outstanding invoice before buying a phone number.")
	default:
		return apierror.Internal(err)
	}
}
