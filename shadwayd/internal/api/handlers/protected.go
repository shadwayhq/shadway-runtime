package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// CaptureProtectedValue vaults a write-only value under the caller's subject. The
// value is encrypted at rest and never echoed back; the response is its masked
// metadata, the same view the inventory renders.
func (s *Server) CaptureProtectedValue(
	ctx context.Context,
	req gen.CaptureProtectedValueRequestObject,
) (gen.CaptureProtectedValueResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.Value == nil || *req.Body.Value == "" {
		return nil, apierror.New(apierror.CodeMissingParameter, "A value is required.").WithParam("value")
	}
	slot, err := protecteddata.ParseSlotKey(req.Body.Slot)
	if err != nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "The slot is not a valid dotted key.").WithParam("slot")
	}
	if !req.Body.Kind.Valid() {
		return nil, apierror.New(apierror.CodeInvalidParameter, "The kind is not recognized.").WithParam("kind")
	}
	// Copy the plaintext out of the decoded body: Capture does not retain it, but
	// the caller's byte slice must outlive nothing beyond this call.
	value := []byte(*req.Body.Value)
	var display []byte
	if req.Body.Display != nil {
		display = []byte(*req.Body.Display)
	}
	meta, err := s.protected.Capture(ctx, service.CaptureParams{
		OrgID:     principal.OrgID,
		Mode:      principal.Mode,
		ActorID:   principal.ActorID,
		Slot:      slot,
		Kind:      protecteddata.Kind(req.Body.Kind),
		Plaintext: value,
		Display:   display,
		Once:      req.Body.Save != nil && *req.Body.Save == gen.Once,
	})
	if err != nil {
		return nil, protectedError(err)
	}
	return gen.CaptureProtectedValue201JSONResponse{
		ProtectedValueResponseJSONResponse: gen.ProtectedValueResponseJSONResponse{
			Body: protectedValueView(meta),
		},
	}, nil
}

// ListProtectedValues returns one page of the caller's protected values as masked
// metadata, one current value per slot. It never carries a value or a projection
// of one.
func (s *Server) ListProtectedValues(
	ctx context.Context,
	req gen.ListProtectedValuesRequestObject,
) (gen.ListProtectedValuesResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.protected.Inventory(
		ctx, principal.OrgID, principal.Mode, principal.ActorID,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After),
	)
	if err != nil {
		return nil, protectedError(err)
	}
	data := make([]gen.ProtectedValue, len(page.Slots))
	for i, slot := range page.Slots {
		data[i] = protectedValueView(slot.Current)
	}
	return gen.ListProtectedValues200JSONResponse{
		ProtectedInventoryResponseJSONResponse: gen.ProtectedInventoryResponseJSONResponse{
			Body: gen.ProtectedInventory{
				Object: gen.ProtectedInventoryObjectList, Data: data,
				HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}

// GetProtectedValue returns one value's masked metadata, scoped to the caller's
// tenant. An id from another tenant is reported as missing, never confirmed.
func (s *Server) GetProtectedValue(
	ctx context.Context,
	req gen.GetProtectedValueRequestObject,
) (gen.GetProtectedValueResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	meta, err := s.protected.Value(ctx, principal.OrgID, principal.Mode, req.ProtectedValueId, principal.ActorID)
	if err != nil {
		return nil, protectedError(err)
	}
	return gen.GetProtectedValue200JSONResponse{
		ProtectedValueResponseJSONResponse: gen.ProtectedValueResponseJSONResponse{
			Body: protectedValueView(meta),
		},
	}, nil
}

// DeleteProtectedValue crypto-erases a value the caller owns. It is idempotent.
func (s *Server) DeleteProtectedValue(
	ctx context.Context,
	req gen.DeleteProtectedValueRequestObject,
) (gen.DeleteProtectedValueResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(principal, "delete vault values"); err != nil {
		return nil, err
	}
	if err := s.protected.Delete(ctx, principal.OrgID, principal.Mode, req.ProtectedValueId, principal.ActorID); err != nil {
		return nil, protectedError(err)
	}
	return gen.DeleteProtectedValue204Response{}, nil
}

// ListProtectedValueAccess returns one page of a value's audit trail, newest
// first, scoped to the caller's org. It reports the disclosure lifecycle, never
// the value.
func (s *Server) ListProtectedValueAccess(
	ctx context.Context,
	req gen.ListProtectedValueAccessRequestObject,
) (gen.ListProtectedValueAccessResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.protected.Access(
		ctx, principal.OrgID, principal.Mode, req.ProtectedValueId, principal.ActorID,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After),
	)
	if err != nil {
		return nil, protectedError(err)
	}
	data := make([]gen.ProtectedAccessEvent, len(page.Events))
	for i, e := range page.Events {
		data[i] = gen.ProtectedAccessEvent{
			Object:      gen.ProtectedAccessEventObjectProtectedAccessEvent,
			Event:       gen.ProtectedAccessEventEvent(e.Event),
			CreatedAt:   e.CreatedAt,
			ActorId:     ptrIfNonEmpty(e.ActorID),
			OperationId: ptrIfNonEmpty(e.OperationID),
		}
	}
	return gen.ListProtectedValueAccess200JSONResponse{
		ProtectedAccessResponseJSONResponse: gen.ProtectedAccessResponseJSONResponse{
			Body: gen.ProtectedAccessList{
				Object: gen.ProtectedAccessListObjectList, Data: data,
				HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}

// ListConsentRules returns one page of the caller's standing permissions, newest
// first: the user-visible Permissions list.
func (s *Server) ListConsentRules(
	ctx context.Context,
	req gen.ListConsentRulesRequestObject,
) (gen.ListConsentRulesResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.protected.ListConsentRules(
		ctx, principal.OrgID, principal.Mode, principal.ActorID,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After),
	)
	if err != nil {
		return nil, protectedError(err)
	}
	data := make([]gen.ConsentRule, len(page.Rules))
	for i, rule := range page.Rules {
		data[i] = consentRuleView(rule)
	}
	return gen.ListConsentRules200JSONResponse{
		ConsentRuleListResponseJSONResponse: gen.ConsentRuleListResponseJSONResponse{
			Body: gen.ConsentRuleList{
				Object: gen.ConsentRuleListObjectList, Data: data,
				HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}

// CreateConsentRule records a standing permission for the caller's subject.
func (s *Server) CreateConsentRule(
	ctx context.Context,
	req gen.CreateConsentRuleRequestObject,
) (gen.CreateConsentRuleResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(principal, "add vault permissions"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "A consent rule is required.")
	}
	slot, err := protecteddata.ParseSlotKey(req.Body.Slot)
	if err != nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "The slot is not a valid dotted key.").WithParam("slot")
	}
	if !req.Body.Sink.Valid() {
		return nil, apierror.New(apierror.CodeInvalidParameter, "The sink is not recognized.").WithParam("sink")
	}
	if !req.Body.Projection.Valid() {
		return nil, apierror.New(apierror.CodeInvalidParameter, "The projection is not recognized.").WithParam("projection")
	}
	rule, err := s.protected.AddConsentRule(ctx, principal.OrgID, principal.Mode, principal.ActorID, protectedstore.AddConsentRuleParams{
		SlotKey:          slot,
		Sink:             protecteddata.Sink(req.Body.Sink),
		DestinationPtn:   req.Body.Destination,
		Projection:       protecteddata.Projection(req.Body.Projection),
		RequiresApproval: req.Body.RequiresApproval != nil && *req.Body.RequiresApproval,
		SpendCap:         spendCapFromWire(req.Body.SpendCap),
	})
	if err != nil {
		return nil, protectedError(err)
	}
	return gen.CreateConsentRule201JSONResponse{
		ConsentRuleResponseJSONResponse: gen.ConsentRuleResponseJSONResponse{
			Body: consentRuleView(rule),
		},
	}, nil
}

// RevokeConsentRule retires a standing permission. Auto-authorization against it
// stops immediately; the operation is idempotent.
func (s *Server) RevokeConsentRule(
	ctx context.Context,
	req gen.RevokeConsentRuleRequestObject,
) (gen.RevokeConsentRuleResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(principal, "remove vault permissions"); err != nil {
		return nil, err
	}
	if err := s.protected.RevokeConsentRule(ctx, principal.OrgID, principal.Mode, req.ConsentRuleId, principal.ActorID); err != nil {
		return nil, protectedError(err)
	}
	return gen.RevokeConsentRule204Response{}, nil
}

// protectedValueView maps a value's operational metadata onto the wire's masked
// view. Zero-value timestamps are absent columns, so they render as null.
func protectedValueView(v protectedstore.ValueMeta) gen.ProtectedValue {
	hasDisplay := v.HasDisplay
	return gen.ProtectedValue{
		Id:         v.ID,
		Object:     gen.ProtectedValueObjectProtectedValue,
		Slot:       v.SlotKey,
		Kind:       gen.ProtectedKind(v.Kind),
		Class:      gen.ProtectedValueClass(v.Class),
		Exposure:   gen.ProtectedValueExposure(v.Exposure),
		Version:    v.Version,
		HasDisplay: &hasDisplay,
		VerifiedAt: ptrTime(v.VerifiedAt),
		ExpiresAt:  ptrTime(v.ExpiresAt),
		CreatedAt:  v.CreatedAt,
	}
}

// consentRuleView maps a stored consent rule onto the wire.
func consentRuleView(r protectedstore.ConsentRule) gen.ConsentRule {
	return gen.ConsentRule{
		Id:               r.ID,
		Object:           gen.ConsentRuleObjectConsentRule,
		Slot:             r.SlotKey,
		Sink:             gen.ProtectedSink(r.Sink),
		Destination:      r.Destination,
		Projection:       gen.ProtectedProjection(r.Projection),
		RequiresApproval: r.RequiresApproval,
		SpendCap:         spendCapToWire(r.SpendCap),
		CreatedAt:        r.CreatedAt,
		RevokedAt:        ptrTime(r.RevokedAt),
	}
}

// spendCapFromWire reads the ceiling a payment consent rule carries. The store
// decides whether one is required for the sink, so this only translates.
func spendCapFromWire(c *gen.SpendCap) *protecteddata.Allowance {
	if c == nil {
		return nil
	}
	return &protecteddata.Allowance{
		MaxAmount:  c.MaxAmount,
		Currency:   c.Currency,
		MerchantID: c.MerchantId,
	}
}

// spendCapToWire renders a stored ceiling. A rule for any sink but payment has
// none, and renders none.
func spendCapToWire(a *protecteddata.Allowance) *gen.SpendCap {
	if a == nil {
		return nil
	}
	return &gen.SpendCap{
		MaxAmount:  a.MaxAmount,
		Currency:   a.Currency,
		MerchantId: a.MerchantID,
	}
}

// protectedError maps a store error onto the wire. A missing value or rule is a
// 404 and a rule the caller got wrong is a 400; anything else is a fault.
func protectedError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return apierror.New(apierror.CodeResourceMissing, "No such protected resource.")
	}
	var rule *protectedstore.RuleError
	if errors.As(err, &rule) {
		return apierror.New(apierror.CodeInvalidParameter, "Invalid consent rule: "+rule.Message+".").WithParam(rule.Param)
	}
	// A deployment without a KMS keeps live values out of the vault by design;
	// that's a missing capability, not a fault.
	if errors.Is(err, protectedstore.ErrLocalProviderLive) {
		return apierror.New(apierror.CodeCapabilityUnavailable, "The vault needs a key management service, which isn't configured on this deployment.")
	}
	if errors.Is(err, protectedstore.ErrSpendCapRequired) {
		return apierror.New(apierror.CodeInvalidParameter,
			"A payment rule needs a spend cap, and no other destination may have one.").WithParam("spend_cap")
	}
	// The payment refusals are caller errors, not faults, and their messages are
	// safe to return: they describe the shape that was expected and never the
	// value that was sent.
	switch {
	case errors.Is(err, service.ErrCardNumberRefused):
		return apierror.New(apierror.CodeInvalidParameter,
			"A payment instrument must be a payment processor reference, not a card number.").WithParam("value")
	case errors.Is(err, service.ErrPaymentDisplayRequired):
		return apierror.New(apierror.CodeMissingParameter,
			"A payment instrument requires a display, such as \"Visa •••• 4242\".").WithParam("display")
	case errors.Is(err, service.ErrPaymentInstrumentNotEnterable):
		return apierror.New(apierror.CodeInvalidParameter,
			"A payment instrument cannot be entered by hand. Capture it through the payment processor.").WithParam("kind")
	}
	return apierror.Internal(err)
}

// ptrTime returns a pointer to t, or nil when t is the zero time, so an absent
// column serializes as null rather than the Go epoch.
func ptrTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// ptrIfNonEmpty returns a pointer to s, or nil when s is empty.
func ptrIfNonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
