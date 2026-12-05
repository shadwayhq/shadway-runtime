package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
)

// The streamed thread operations (createThread, sendThreadMessage,
// streamThread) are hand-mounted in the app; these are the one-response ones.

func (s *Server) ListThreads(ctx context.Context, req gen.ListThreadsRequestObject) (gen.ListThreadsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.threads == nil {
		return nil, threadsUnavailable()
	}
	list, err := s.threads.List(ctx, p, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, threadError(err)
	}
	return gen.ListThreads200JSONResponse{ThreadListResponseJSONResponse: gen.ThreadListResponseJSONResponse{Body: list}}, nil
}

func (s *Server) GetThread(ctx context.Context, req gen.GetThreadRequestObject) (gen.GetThreadResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.threads == nil {
		return nil, threadsUnavailable()
	}
	thread, err := s.threads.Get(ctx, p, req.ThreadId)
	if err != nil {
		return nil, threadError(err)
	}
	return gen.GetThread200JSONResponse{ThreadResponseJSONResponse: gen.ThreadResponseJSONResponse{Body: thread}}, nil
}

// threadError maps a thread failure to the wire. Starting a thread runs the
// agent and mandate create paths, so their refusals read exactly as they
// would from POST /v1/agents and POST /v1/mandates.
func threadError(err error) error {
	if wire, ok := threads.WireError(err); ok {
		return wire
	}
	switch {
	case errors.Is(err, service.ErrModelNotAllowed):
		return apierror.New(apierror.CodeInvalidParameter, "This workspace doesn't allow the model its jobs run on. An admin can allow it, or pick a default model, in Settings → Models.")
	case errors.Is(err, service.ErrInvalidCapabilityConfig), errors.Is(err, service.ErrInvalidAgentClassification):
		return apierror.New(apierror.CodeInvalidRequest, err.Error())
	}
	return mandateError(err)
}

func threadsUnavailable() error {
	return apierror.New(apierror.CodeCapabilityUnavailable, "Threads are unavailable on this deployment.")
}
