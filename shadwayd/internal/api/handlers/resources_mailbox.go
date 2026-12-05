package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const noSuchMailbox = "No such mailbox."

func (s *Server) CreateMailboxResource(ctx context.Context, req gen.CreateMailboxResourceRequestObject) (gen.CreateMailboxResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.mailboxResources == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Mailbox connections are not enabled on this deployment.")
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "provider is required.").WithParam("provider")
	}
	if !req.Body.Provider.Valid() {
		return nil, apierror.New(apierror.CodeInvalidParameter, "provider must be gmail or outlook.").WithParam("provider")
	}
	mb, err := s.mailboxResources.Create(ctx, p.OrgID, p.Mode, p.HumanUserID, req.Params.IdempotencyKey, string(req.Body.Provider), derefStr(req.Body.ReturnUrl))
	if err != nil {
		switch {
		case errors.Is(err, service.ErrMailboxNotEntitled):
			return nil, apierror.New(apierror.CodeCapabilityNotEnabled, "Connecting a mailbox requires the mailbox add-on.")
		case errors.Is(err, service.ErrMailboxProviderUnavailable):
			return nil, apierror.New(apierror.CodeCapabilityUnavailable, "This mail service is not enabled on this deployment.").WithParam("provider")
		case errors.Is(err, service.ErrMailboxReturnURL):
			return nil, apierror.New(apierror.CodeInvalidParameter, "return_url must be an absolute URL on an allowed origin.").WithParam("return_url")
		default:
			return nil, apierror.Internal(err)
		}
	}
	return gen.CreateMailboxResource201JSONResponse{MailboxResourceResponseJSONResponse: gen.MailboxResourceResponseJSONResponse{Body: mailboxResourceView(mb, p.Mode)}}, nil
}

func (s *Server) GetMailboxResource(ctx context.Context, req gen.GetMailboxResourceRequestObject) (gen.GetMailboxResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.mailboxResources == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, noSuchMailbox)
	}
	mb, err := s.mailboxResources.Get(ctx, p.OrgID, p.Mode, req.MailboxResourceId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, noSuchMailbox)
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetMailboxResource200JSONResponse{MailboxResourceResponseJSONResponse: gen.MailboxResourceResponseJSONResponse{Body: mailboxResourceView(mb, p.Mode)}}, nil
}

func (s *Server) ListMailboxResources(ctx context.Context, req gen.ListMailboxResourcesRequestObject) (gen.ListMailboxResourcesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.mailboxResources == nil {
		// A deployment without the mailbox provider simply has no mailboxes.
		return gen.ListMailboxResources200JSONResponse{MailboxResourceListResponseJSONResponse: gen.MailboxResourceListResponseJSONResponse{
			Body: gen.MailboxResourceList{Object: gen.MailboxResourceListObjectList, Data: []gen.MailboxResource{}},
		}}, nil
	}
	page, err := s.mailboxResources.List(ctx, p.OrgID, p.Mode, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.MailboxResource, len(page.Mailboxes))
	for i, mb := range page.Mailboxes {
		data[i] = mailboxResourceView(mb, p.Mode)
	}
	return gen.ListMailboxResources200JSONResponse{MailboxResourceListResponseJSONResponse: gen.MailboxResourceListResponseJSONResponse{
		Body: gen.MailboxResourceList{Object: gen.MailboxResourceListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func (s *Server) ReleaseMailboxResource(ctx context.Context, req gen.ReleaseMailboxResourceRequestObject) (gen.ReleaseMailboxResourceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.mailboxResources == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, noSuchMailbox)
	}
	mb, err := s.mailboxResources.Release(ctx, p.OrgID, p.Mode, req.MailboxResourceId)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrNotFound):
			return nil, apierror.New(apierror.CodeResourceMissing, noSuchMailbox)
		case errors.Is(err, storage.ErrInvalidResourceState):
			return nil, apierror.New(apierror.CodeConflict, "The mailbox is changing state; retry shortly.")
		default:
			return nil, apierror.Internal(err)
		}
	}
	return gen.ReleaseMailboxResource200JSONResponse{MailboxResourceResponseJSONResponse: gen.MailboxResourceResponseJSONResponse{Body: mailboxResourceView(mb, p.Mode)}}, nil
}

func mailboxResourceView(mb service.MailboxResource, mode string) gen.MailboxResource {
	return gen.MailboxResource{
		Id:         mb.ID,
		Object:     gen.MailboxResourceObjectMailboxResource,
		Provider:   gen.MailboxProvider(mb.Provider),
		Status:     gen.MailboxResourceStatus(mb.Status),
		Address:    ptrIfNonEmpty(mb.Address),
		ConnectUrl: ptrIfNonEmpty(mb.ConnectURL),
		Source:     ptrIfNonEmpty(mb.SourceID),
		Livemode:   mode == "live",
		CreatedAt:  mb.CreatedAt,
		UpdatedAt:  mb.UpdatedAt,
	}
}
