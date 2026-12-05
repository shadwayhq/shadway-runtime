package service

import (
	"context"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// AuditEventStore is the slice of storage the audit log reads.
type AuditEventStore interface {
	ListAuditEvents(ctx context.Context, f storage.AuditEventFilter) ([]storage.AuditEvent, error)
}

// AuditEvents is the use-case behind GET /v1/audit_events. The rows are
// written by the API middleware, not here.
type AuditEvents struct {
	store AuditEventStore
}

// NewAuditEvents builds the audit log reader over a store.
func NewAuditEvents(store AuditEventStore) *AuditEvents { return &AuditEvents{store: store} }

// AuditEventQuery selects a page of one org's audit log in one mode. An
// action ending in "." is a prefix; any other is an exact name.
type AuditEventQuery struct {
	OrgID   string
	Mode    string
	Actions []string
	Actor   string
	Limit   int
	After   string
}

// AuditEventPage is one page of audit events, newest first.
type AuditEventPage struct {
	Events     []storage.AuditEvent
	HasMore    bool
	NextCursor string
}

// List returns a page of audit events. A cursor that was not issued here is
// ErrInvalidCursor.
func (s *AuditEvents) List(ctx context.Context, q AuditEventQuery) (AuditEventPage, error) {
	afterCreated, afterID, err := decodeAfter(q.After)
	if err != nil {
		return AuditEventPage{}, err
	}
	f := storage.AuditEventFilter{
		OrgID: q.OrgID, Mode: q.Mode, Actor: q.Actor,
		Limit: int32(q.Limit + 1), AfterCreated: afterCreated, AfterID: afterID,
	}
	for _, a := range q.Actions {
		if strings.HasSuffix(a, ".") {
			f.ActionPrefixes = append(f.ActionPrefixes, a)
		} else {
			f.Actions = append(f.Actions, a)
		}
	}
	rows, err := s.store.ListAuditEvents(ctx, f)
	if err != nil {
		return AuditEventPage{}, err
	}
	page, more, next := paginate(rows, q.Limit, func(e storage.AuditEvent) (time.Time, string) { return e.CreatedAt, e.ID })
	return AuditEventPage{Events: page, HasMore: more, NextCursor: next}, nil
}
