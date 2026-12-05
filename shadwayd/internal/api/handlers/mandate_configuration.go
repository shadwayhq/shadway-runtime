package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandateview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// UpdateMandateConfiguration writes a confirmed, versioned configuration.
func (s *Server) UpdateMandateConfiguration(ctx context.Context, request gen.UpdateMandateConfigurationRequestObject) (gen.UpdateMandateConfigurationResponseObject, error) {
	principal, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidRequest, "A configuration is required.")
	}
	mandate, err := s.mandates.UpdateConfiguration(ctx, principal.OrgID, principal.Mode, principal.ActorID, request.MandateId, *request.Body)
	if errors.Is(err, storage.ErrConfigurationConflict) {
		return nil, apierror.New(apierror.CodeConflict, "The mandate configuration changed. Read it again before applying a replacement.")
	}
	if err != nil {
		return nil, mandateError(err)
	}
	view, err := mandateview.Project(mandate)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateMandateConfiguration200JSONResponse{MandateResponseJSONResponse: gen.MandateResponseJSONResponse{Body: view}}, nil
}
