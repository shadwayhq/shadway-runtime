package handlers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/approvalview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/eventview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandateview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// CreateMandate compiles a public authority into a signed, running mandate.
func (s *Server) CreateMandate(ctx context.Context, req gen.CreateMandateRequestObject) (gen.CreateMandateResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}

	var authority gen.Authority
	if req.Body.Authority != nil {
		authority = *req.Body.Authority
	}
	mandate, err := s.mandates.CreateMandate(ctx, p.OrgID, p.Mode, p.ActorID, service.NewMandate{
		AgentID:   req.Body.Agent,
		Objective: req.Body.Objective,
		Guidance:  derefSlice(req.Body.Guidance),
		Deadline:  req.Body.Deadline,
		ExpiresAt: req.Body.ExpiresAt,
		Authority: authority,
		Metadata:  derefMetadata(req.Body.Metadata),
	})
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateMandate201JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}

// GetMandate reads one mandate within the caller's organization and mode.
func (s *Server) GetMandate(ctx context.Context, req gen.GetMandateRequestObject) (gen.GetMandateResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	mandate, err := s.mandates.Mandate(ctx, p.OrgID, p.Mode, req.MandateId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such mandate.")
		}
		return nil, apierror.Internal(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	if mandate.CurrentApprovalID != nil && req.Params.Expand != nil &&
		slices.Contains(*req.Params.Expand, gen.CurrentApproval) {
		approval, err := s.approvals.Approval(
			ctx,
			p.OrgID,
			p.Mode,
			*mandate.CurrentApprovalID,
		)
		if err != nil {
			return nil, approvalError(err)
		}
		approvalView, err := approvalview.Project(approval)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		expanded := new(gen.ExpandableApproval)
		if err := expanded.FromApproval(approvalView); err != nil {
			return nil, apierror.Internal(err)
		}
		view.CurrentApproval = expanded
	}
	return gen.GetMandate200JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}

// PauseMandate requests a stop at the running mandate's next durable boundary.
func (s *Server) PauseMandate(ctx context.Context, req gen.PauseMandateRequestObject) (gen.PauseMandateResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	reason := ""
	if req.Body != nil {
		reason = derefStr(req.Body.Reason)
	}
	mandate, err := s.mandates.PauseMandate(ctx, p.OrgID, p.Mode, req.MandateId, reason)
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.PauseMandate200JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}

// ResumeMandate prepares and starts a fresh run of a paused mandate.
func (s *Server) ResumeMandate(ctx context.Context, req gen.ResumeMandateRequestObject) (gen.ResumeMandateResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	reason := ""
	if req.Body != nil {
		reason = derefStr(req.Body.Reason)
	}
	mandate, err := s.mandates.ResumeMandate(ctx, p.OrgID, p.Mode, req.MandateId, reason)
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.ResumeMandate200JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}

// CancelMandate permanently stops future work under a mandate.
func (s *Server) CancelMandate(ctx context.Context, req gen.CancelMandateRequestObject) (gen.CancelMandateResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	reason := ""
	if req.Body != nil {
		reason = derefStr(req.Body.Reason)
	}
	mandate, err := s.mandates.CancelMandate(ctx, p.OrgID, p.Mode, req.MandateId, reason)
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CancelMandate200JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}

// ListMandates returns a page of mandates newest first.
func (s *Server) ListMandates(ctx context.Context, req gen.ListMandatesRequestObject) (gen.ListMandatesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.mandates.ListMandates(ctx, p.OrgID, p.Mode, mandateQuery(req.Params),
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Mandate, len(page.Mandates))
	for i, m := range page.Mandates {
		view, err := mandateview.Project(m)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListMandates200JSONResponse{MandateListResponseJSONResponse: gen.MandateListResponseJSONResponse{
		Body: gen.MandateList{Object: gen.MandateListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// ListMandateEvents returns a page of one mandate's public events in ascending
// sequence order — the contract's deterministic gap-recovery read, unlike the
// workspace listing's newest-first view of the same stream.
func (s *Server) ListMandateEvents(ctx context.Context, req gen.ListMandateEventsRequestObject) (gen.ListMandateEventsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.events.ListMandateEvents(ctx, p.OrgID, p.Mode, req.MandateId,
		resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Event, len(page.Events))
	for i, e := range page.Events {
		view, err := eventview.Project(e, p.Mode)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListMandateEvents200JSONResponse{EventListResponseJSONResponse: gen.EventListResponseJSONResponse{
		Body: gen.EventList{Object: gen.EventListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// mandateQuery reads the optional status[] and agent filters off the query params.
func mandateQuery(params gen.ListMandatesParams) service.MandateQuery {
	var q service.MandateQuery
	if params.Status != nil {
		q.Statuses = make([]string, len(*params.Status))
		for i, s := range *params.Status {
			q.Statuses[i] = string(s)
		}
	}
	q.Agent = derefStr(params.Agent)
	return q
}

// mandateError maps a create-path failure to its wire error. The service reports
// failures in its own vocabulary — sentinels, typed capability errors, and the
// compiler's classified [ontology.Error] — so the mapping to the HTTP catalog and
// the offending parameter lives here, at the boundary, in one place.
func mandateError(err error) error {
	var limit *storage.PlanLimitError
	if errors.As(err, &limit) {
		if limit.Reason == "mandate_creations_per_day" {
			return apierror.New(apierror.CodeRateLimited, "Daily mandate creation limit reached.").WithRetryAfter(time.Until(limit.RetryAt))
		}
		if limit.Reason == "billing_blocked" {
			return apierror.New(apierror.CodePaymentRequired, "The billing balance is used up or the last payment failed. Top up or update the card, then retry.")
		}
		if limit.Reason == "mandate_lifetime" {
			return apierror.New(apierror.CodeInvalidParameter, "Mandate expiry exceeds the plan limit.").WithParam("expires_at")
		}
		return apierror.New(apierror.CodeCapacityLimited, "Open mandate limit reached; finish or cancel an existing mandate.")
	}

	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such mandate.")
	case errors.Is(err, service.ErrAgentNotFound):
		return apierror.New(apierror.CodeInvalidParameter, "No such agent.").WithParam("agent")
	case errors.Is(err, service.ErrModelUnsupported):
		return apierror.New(apierror.CodeModelUnsupported, "The agent's model is not supported.")
	}

	var availability *service.CapabilityAvailabilityError
	if errors.As(err, &availability) {
		var code apierror.Code
		var message string
		switch availability.Reason {
		case service.CapabilityProviderMissing:
			code, message = apierror.CodeCapabilityProviderUnavailable, "Capability "+availability.Name+" is not available on this deployment. Contact the operator to configure its provider."
		case service.CapabilityNotEnabled:
			code, message = apierror.CodeCapabilityNotEnabled, "Your organization does not have an active add-on for capability "+availability.Name+" in this mode. Enable or reactivate the add-on."
		case service.CapabilityCatalogMissing:
			code, message = apierror.CodeCapabilityCatalogUnavailable, "Capability "+availability.Name+" has a configured provider and active add-on, but its executable catalog entry is missing. Contact the operator to synchronize the managed catalog."
		case service.CapabilityActionUnavailable:
			code, message = apierror.CodeCapabilityUnavailable, "Capability "+availability.Name+" is registered but is not active and executable."
		default:
			return apierror.Internal(err)
		}
		return apierror.New(code, message).WithParam("authority.capabilities")
	}

	var unknown *service.CapabilityUnknownError
	if errors.As(err, &unknown) {
		return apierror.New(apierror.CodeCapabilityUnknown, "Capability "+unknown.Name+" is not registered. Check the name against GET /v1/capabilities.").WithParam("authority.capabilities")
	}
	var notGranted *service.CapabilityNotGrantedError
	if errors.As(err, &notGranted) {
		return apierror.New(apierror.CodeInvalidParameter,
			"Capability "+notGranted.Name+" is not granted by this agent. Grant the required actions to the agent or narrow authority.capabilities to actions it holds.").WithParam("authority.capabilities")
	}
	var amendmentConflict *service.AmendmentConflictError
	if errors.Is(err, storage.ErrConfigurationConflict) {
		return apierror.New(apierror.CodeConflict, "The mandate configuration changed. Read it again before amending authority.")
	}
	if errors.As(err, &amendmentConflict) {
		return apierror.New(
			apierror.CodeConflict,
			fmt.Sprintf(
				"Authority version changed: expected %d, current version is %d.",
				amendmentConflict.Expected,
				amendmentConflict.Actual,
			),
		).WithParam("expected_version")
	}

	var limitErr *workspacelimits.LimitError
	if errors.As(err, &limitErr) {
		return apierror.New(apierror.CodeLimitExceeded, limitErr.Message).WithParam(limitErr.Param)
	}

	var compileErr *ontology.Error
	if errors.As(err, &compileErr) {
		return compileError(compileErr)
	}
	return apierror.Internal(err)
}

// compileError maps the compiler's classified error to the wire catalog, preserving
// the offending request field so a caller can fix the exact clause that was wrong.
func compileError(e *ontology.Error) error {
	switch e.Code {
	case ontology.CodeInvalidRequest:
		return apierror.New(apierror.CodeInvalidRequest, e.Msg)
	case ontology.CodeInvalidParameter:
		out := apierror.New(apierror.CodeInvalidParameter, e.Msg)
		if e.Param != "" {
			out = out.WithParam(e.Param)
		}
		return out
	case ontology.CodeInvalidState:
		return apierror.New(apierror.CodeInvalidState, e.Msg)
	default:
		// CodeInternal (and any future code) is a service assembly bug, never caller
		// data — surfacing it as anything but 500 would blame the caller for ours.
		return apierror.Internal(e)
	}
}
