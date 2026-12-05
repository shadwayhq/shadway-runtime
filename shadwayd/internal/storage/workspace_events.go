package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Workspace event subject types.
const (
	SubjectCapability = "capability"
	SubjectConnection = "connection"
	SubjectAutomation = "automation"
)

// WorkspaceEvent is one appended workspace event.
type WorkspaceEvent struct {
	ID          string
	OrgID       string
	Mode        string
	Sequence    int64
	Type        string
	SubjectType string
	SubjectID   string
	Data        []byte
	OccurredAt  time.Time
	CreatedAt   time.Time
}

// WorkspaceEventInput is an event to append. DedupeKey is the identity of the
// change it records: appending the same key twice keeps the first.
type WorkspaceEventInput struct {
	Type        string
	SubjectType string
	SubjectID   string
	Data        []byte
	DedupeKey   string
	OccurredAt  time.Time
}

// AppendWorkspaceEvents appends events in their own transaction, for a
// producer whose change was already committed elsewhere (a connector health
// check, a scheduler).
func (s *Store) AppendWorkspaceEvents(ctx context.Context, orgID, mode string, evs ...WorkspaceEventInput) error {
	if len(evs) == 0 {
		return nil
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		return appendWorkspaceEvents(ctx, q, orgID, mode, evs)
	})
}

// appendWorkspaceEvents appends events inside the caller's transaction, so an
// event commits with the change it records. Sequence numbers are reserved in
// one locked update; a deduplicated event leaves a gap, which the contract
// allows.
func appendWorkspaceEvents(ctx context.Context, q *sqlcgen.Queries, orgID, mode string, evs []WorkspaceEventInput) error {
	if len(evs) == 0 {
		return nil
	}
	if err := q.EnsureWorkspaceEventSeq(ctx, sqlcgen.EnsureWorkspaceEventSeqParams{OrgID: orgID, Mode: mode}); err != nil {
		return fmt.Errorf("storage: ensure workspace event sequence: %w", err)
	}
	first, err := q.TakeWorkspaceEventSeq(ctx, sqlcgen.TakeWorkspaceEventSeqParams{OrgID: orgID, Mode: mode, Count: int64(len(evs))})
	if err != nil {
		return fmt.Errorf("storage: take workspace event sequence: %w", err)
	}
	for i, ev := range evs {
		if _, err := q.InsertWorkspaceEvent(ctx, sqlcgen.InsertWorkspaceEventParams{
			ID: ids.New("wev"), OrgID: orgID, Mode: mode, Sequence: first + int64(i),
			Type: ev.Type, SubjectType: ev.SubjectType, SubjectID: ev.SubjectID,
			Data: jsonOrEmptyObject(ev.Data), OccurredAt: ev.OccurredAt.UTC(), DedupeKey: ev.DedupeKey,
		}); err != nil {
			return fmt.Errorf("storage: insert workspace event %s: %w", ev.Type, err)
		}
	}
	return nil
}

// GetWorkspaceEvent reads one event in the caller's scope.
func (s *Store) GetWorkspaceEvent(ctx context.Context, id, orgID, mode string) (WorkspaceEvent, error) {
	row, err := s.q.GetWorkspaceEvent(ctx, sqlcgen.GetWorkspaceEventParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkspaceEvent{}, ErrNotFound
	}
	if err != nil {
		return WorkspaceEvent{}, fmt.Errorf("storage: get workspace event %s: %w", id, err)
	}
	return workspaceEventFromRow(row), nil
}

// WorkspaceEventFilter narrows a listing. Empty fields do not filter.
type WorkspaceEventFilter struct {
	SubjectID string
	Type      string
}

// ListWorkspaceEvents pages events newest first, strictly below beforeSeq when
// it is positive.
func (s *Store) ListWorkspaceEvents(ctx context.Context, orgID, mode string, f WorkspaceEventFilter, limit int32, beforeSeq int64) ([]WorkspaceEvent, error) {
	params := sqlcgen.ListWorkspaceEventsParams{OrgID: orgID, Mode: mode, Limit: limit}
	if beforeSeq > 0 {
		params.BeforeSequence = &beforeSeq
	}
	if f.SubjectID != "" {
		params.SubjectID = &f.SubjectID
	}
	if f.Type != "" {
		params.Type = &f.Type
	}
	rows, err := s.q.ListWorkspaceEvents(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("storage: list workspace events: %w", err)
	}
	out := make([]WorkspaceEvent, len(rows))
	for i, r := range rows {
		out[i] = workspaceEventFromRow(r)
	}
	return out, nil
}

// WorkspaceEventsAfter reads events oldest first strictly after afterSeq.
func (s *Store) WorkspaceEventsAfter(ctx context.Context, orgID, mode string, afterSeq int64, limit int32) ([]WorkspaceEvent, error) {
	rows, err := s.q.WorkspaceEventsAfter(ctx, sqlcgen.WorkspaceEventsAfterParams{OrgID: orgID, Mode: mode, Sequence: afterSeq, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: read workspace events after %d: %w", afterSeq, err)
	}
	out := make([]WorkspaceEvent, len(rows))
	for i, r := range rows {
		out[i] = workspaceEventFromRow(r)
	}
	return out, nil
}

func workspaceEventFromRow(r sqlcgen.WorkspaceEvent) WorkspaceEvent {
	return WorkspaceEvent{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, Sequence: r.Sequence, Type: r.Type,
		SubjectType: r.SubjectType, SubjectID: r.SubjectID, Data: r.Data,
		OccurredAt: r.OccurredAt, CreatedAt: r.CreatedAt,
	}
}
