package storage

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// NewAuditEvent is one successful mutating API call to record. Empty optional
// strings are stored as null.
type NewAuditEvent struct {
	ID          string
	OrgID       string
	Mode        string
	Action      string
	OperationID string
	TargetType  string
	TargetID    string
	ActorType   string // "user" or "api_key"
	ActorUserID string
	ActorID     string
	APIKeyID    string
	IP          netip.Addr // the zero Addr is stored as null
	UserAgent   string
	RequestID   string
	Status      int
}

// AuditEvent is a recorded audit row as the list endpoint reads it.
// APIKeyName is the key's current name, joined at read time, so a renamed key
// shows its new name on old rows.
type AuditEvent struct {
	ID          string
	Action      string
	TargetType  string
	TargetID    *string
	ActorType   string
	ActorUserID *string
	APIKeyID    *string
	APIKeyName  *string
	IP          *string
	RequestID   string
	CreatedAt   time.Time
}

// AuditEventFilter selects a page of an org's audit events in one mode.
// Actions match exactly and ActionPrefixes by prefix; both empty means every
// action. An empty Actor means every actor.
type AuditEventFilter struct {
	OrgID          string
	Mode           string
	Actions        []string
	ActionPrefixes []string
	Actor          string
	Limit          int32
	AfterCreated   *time.Time
	AfterID        *string
}

// InsertAuditEvent records one audit row.
func (s *Store) InsertAuditEvent(ctx context.Context, e NewAuditEvent) error {
	var ip *netip.Addr
	if e.IP.IsValid() {
		ip = &e.IP
	}
	err := s.q.InsertAuditEvent(ctx, sqlcgen.InsertAuditEventParams{
		ID: e.ID, OrgID: e.OrgID, Mode: e.Mode, Action: e.Action, OperationID: e.OperationID,
		TargetType: e.TargetType, TargetID: strPtr(e.TargetID),
		ActorType: e.ActorType, ActorUserID: strPtr(e.ActorUserID), ActorID: strPtr(e.ActorID),
		ApiKeyID: strPtr(e.APIKeyID), Ip: ip, UserAgent: strPtr(e.UserAgent),
		RequestID: e.RequestID, Status: int32(e.Status),
	})
	if err != nil {
		return fmt.Errorf("storage: insert audit event %s: %w", e.Action, err)
	}
	return nil
}

// ListAuditEvents returns up to f.Limit events newest first, resuming strictly
// after (AfterCreated, AfterID) when set. The caller passes page size plus one
// to learn whether another page exists.
func (s *Store) ListAuditEvents(ctx context.Context, f AuditEventFilter) ([]AuditEvent, error) {
	rows, err := s.q.ListAuditEvents(ctx, sqlcgen.ListAuditEventsParams{
		OrgID: f.OrgID, Mode: f.Mode, Actions: f.Actions, ActionPrefixes: f.ActionPrefixes,
		Actor: strPtr(f.Actor), AfterCreated: f.AfterCreated, AfterID: f.AfterID, Limit: f.Limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list audit events for %s: %w", f.OrgID, err)
	}
	events := make([]AuditEvent, len(rows))
	for i, row := range rows {
		var ip *string
		if row.Ip != nil {
			v := row.Ip.String()
			ip = &v
		}
		events[i] = AuditEvent{
			ID: row.ID, Action: row.Action, TargetType: row.TargetType, TargetID: row.TargetID,
			ActorType: row.ActorType, ActorUserID: row.ActorUserID, APIKeyID: row.ApiKeyID,
			APIKeyName: row.ApiKeyName, IP: ip, RequestID: row.RequestID, CreatedAt: row.CreatedAt,
		}
	}
	return events, nil
}
