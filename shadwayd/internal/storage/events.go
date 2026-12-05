package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Event is one immutable public event, as stored. Data is the variant's `data`
// object as raw JSON; the API layer wraps it with the base fields and the type
// discriminator to reconstruct the full contract Event.
type Event struct {
	ID         string
	OrgID      string
	Mode       string
	MandateID  string
	Sequence   int64
	Type       string
	Data       []byte
	OccurredAt time.Time
}

// GetEvent reads one event within an organization and mode.
func (s *Store) GetEvent(ctx context.Context, id, orgID, mode string) (Event, error) {
	row, err := s.q.GetEvent(ctx, sqlcgen.GetEventParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, ErrNotFound
	}
	if err != nil {
		return Event{}, fmt.Errorf("storage: get event %s: %w", id, err)
	}
	return eventFromRow(row), nil
}

// EventFilter narrows a workspace event listing. A nil/empty field is no filter
// on that dimension, so any combination composes.
type EventFilter struct {
	Types   []string // event types to include; empty means all
	Mandate string   // one mandate id; empty means all mandates
}

// ListEvents returns up to limit workspace events, newest occurrence first,
// narrowed by the filter and resuming strictly after the (afterOccurred,
// afterID) cursor when set.
func (s *Store) ListEvents(ctx context.Context, orgID, mode string, filter EventFilter, limit int32, afterOccurred *time.Time, afterID *string) ([]Event, error) {
	rows, err := s.q.ListEvents(ctx, sqlcgen.ListEventsParams{
		OrgID: orgID, Mode: mode, Types: filter.Types, Mandate: strPtr(filter.Mandate),
		Limit: limit, AfterOccurred: afterOccurred, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list events for %s/%s: %w", orgID, mode, err)
	}
	events := make([]Event, len(rows))
	for i, row := range rows {
		events[i] = eventFromRow(row)
	}
	return events, nil
}

// ListEventsAsc returns up to limit workspace events in ascending occurrence
// order, resuming strictly after the (afterOccurred, afterID) cursor when set.
// This is the workspace stream's follow read, keyed on the same (occurred_at,
// id) position the REST list cursor names.
func (s *Store) ListEventsAsc(ctx context.Context, orgID, mode string, afterOccurred *time.Time, afterID *string, limit int32) ([]Event, error) {
	rows, err := s.q.ListEventsAsc(ctx, sqlcgen.ListEventsAscParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterOccurred: afterOccurred, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list events asc for %s/%s: %w", orgID, mode, err)
	}
	events := make([]Event, len(rows))
	for i, row := range rows {
		events[i] = eventFromRow(row)
	}
	return events, nil
}

// ListMandateEventsAsc returns up to limit of one mandate's events in ascending
// sequence order, resuming strictly after afterSeq (0 means from the start).
func (s *Store) ListMandateEventsAsc(ctx context.Context, orgID, mode, mandateID string, afterSeq int64, limit int32) ([]Event, error) {
	rows, err := s.q.ListMandateEventsAsc(ctx, sqlcgen.ListMandateEventsAscParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Sequence: afterSeq, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list events for mandate %s: %w", mandateID, err)
	}
	events := make([]Event, len(rows))
	for i, row := range rows {
		events[i] = eventFromRow(row)
	}
	return events, nil
}

func eventFromRow(row sqlcgen.Event) Event {
	return Event{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID,
		Sequence: row.Sequence, Type: row.Type, Data: row.Data, OccurredAt: row.OccurredAt,
	}
}
