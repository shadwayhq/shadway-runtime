package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/amendmentview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// CreateMandateAmendment replaces a mandate's authority with an immutable,
// signed version authorized by the calling actor.
func (s *Server) CreateMandateAmendment(
	ctx context.Context,
	req gen.CreateMandateAmendmentRequestObject,
) (gen.CreateMandateAmendmentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A request body is required.")
	}
	amendment, err := s.mandates.CreateMandateAmendment(
		ctx,
		p.OrgID,
		p.Mode,
		p.ActorID,
		req.MandateId,
		service.NewMandateAmendment{
			Authority:       req.Body.Authority,
			Reason:          req.Body.Reason,
			ExpectedVersion: req.Body.ExpectedVersion,
		},
	)
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := amendmentview.Project(amendment)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.CreateMandateAmendment201JSONResponse{
		MandateAmendmentResponseJSONResponse: gen.MandateAmendmentResponseJSONResponse{Body: view},
	}, nil
}

// ListMandateAmendments returns one mandate's immutable authority history.
func (s *Server) ListMandateAmendments(
	ctx context.Context,
	req gen.ListMandateAmendmentsRequestObject,
) (gen.ListMandateAmendmentsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.mandates.ListMandateAmendments(
		ctx,
		p.OrgID,
		p.Mode,
		req.MandateId,
		resolveLimit(req.Params.Limit),
		derefStr(req.Params.After),
	)
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(
				apierror.CodeInvalidParameter,
				"The pagination cursor is not valid.",
			).WithParam("after")
		}
		return nil, mandateError(err)
	}
	data := make([]gen.MandateAmendment, len(page.Amendments))
	for i, amendment := range page.Amendments {
		view, err := amendmentview.Project(amendment)
		if err != nil {
			return nil, apierror.Internal(err)
		}
		data[i] = view
	}
	return gen.ListMandateAmendments200JSONResponse{
		MandateAmendmentListResponseJSONResponse: gen.MandateAmendmentListResponseJSONResponse{
			Body: gen.MandateAmendmentList{
				Object:     gen.MandateAmendmentListObjectList,
				Data:       data,
				HasMore:    page.HasMore,
				NextCursor: nextCursor(page.NextCursor),
			},
		},
	}, nil
}
