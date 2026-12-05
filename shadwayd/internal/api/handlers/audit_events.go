package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListAuditEvents serves the workspace audit log in the caller's mode.
//
// An API key may read it: a key is already an org-wide secret that can make
// every change the log records. A dashboard session needs billing-management
// permission, the same bar as the other workspace-admin settings, because
// the log names every member's activity and source IP.
func (s *Server) ListAuditEvents(ctx context.Context, req gen.ListAuditEventsRequestObject) (gen.ListAuditEventsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if p.APIKeyID == "" && (p.HumanUserID == "" || !p.BillingAdmin) {
		return nil, apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with billing-management permission is required.")
	}
	if s.auditEvents == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "The audit log is unavailable on this deployment.")
	}
	page, err := s.auditEvents.List(ctx, service.AuditEventQuery{
		OrgID:   p.OrgID,
		Mode:    p.Mode,
		Actions: derefSlice(req.Params.Action),
		Actor:   derefStr(req.Params.Actor),
		Limit:   resolveLimit(req.Params.Limit),
		After:   derefStr(req.Params.After),
	})
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.AuditEvent, len(page.Events))
	for i, e := range page.Events {
		data[i] = auditEventView(e)
	}
	var next *string
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	return gen.ListAuditEvents200JSONResponse{AuditEventListResponseJSONResponse: gen.AuditEventListResponseJSONResponse{
		Body: gen.AuditEventList{Object: gen.AuditEventListObjectList, Data: data, HasMore: page.HasMore, NextCursor: next},
	}}, nil
}

func auditEventView(e storage.AuditEvent) gen.AuditEvent {
	return gen.AuditEvent{
		Id:     e.ID,
		Object: gen.AuditEventObjectAuditEvent,
		Action: e.Action,
		Target: gen.AuditEventTarget{Type: e.TargetType, Id: e.TargetID},
		Actor: gen.AuditEventActor{
			Type:       gen.AuditEventActorType(e.ActorType),
			UserId:     e.ActorUserID,
			ApiKeyId:   e.APIKeyID,
			ApiKeyName: e.APIKeyName,
		},
		Ip:         e.IP,
		RequestId:  e.RequestID,
		OccurredAt: e.CreatedAt.UTC(),
	}
}
