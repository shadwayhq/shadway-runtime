package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Events is the use-cases behind the read-only events endpoints. The workspace
// listing orders by occurrence, so its cursor is over (occurred_at, id) rather
// than creation order — the one place a list keys on something other than
// created_at.
type Events struct {
	store *storage.Store
}

// NewEvents builds the event use-cases over a store.
func NewEvents(store *storage.Store) *Events { return &Events{store: store} }

// Event reads one event within the caller's organization and mode.
func (s *Events) Event(ctx context.Context, orgID, mode, id string) (storage.Event, error) {
	return s.store.GetEvent(ctx, id, orgID, mode)
}

// EventQuery narrows a listing by event type and/or mandate. Empty fields mean
// no filter on that dimension.
type EventQuery struct {
	Types   []string
	Mandate string
}

// EventPage is one page of events plus whether more follow and the resume cursor.
type EventPage struct {
	Events     []storage.Event
	HasMore    bool
	NextCursor string
}

// ListEvents returns a page of workspace events, newest occurrence first.
func (s *Events) ListEvents(ctx context.Context, orgID, mode string, q EventQuery, limit int, after string) (EventPage, error) {
	afterOccurred, afterID, err := decodeAfter(after)
	if err != nil {
		return EventPage{}, err
	}
	rows, err := s.store.ListEvents(ctx, orgID, mode,
		storage.EventFilter{Types: q.Types, Mandate: q.Mandate}, int32(limit+1), afterOccurred, afterID)
	if err != nil {
		return EventPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e storage.Event) (time.Time, string) {
		return e.OccurredAt, e.ID
	})
	return EventPage{Events: page, HasMore: hasMore, NextCursor: next}, nil
}

// ListMandateEvents returns a page of one mandate's events in ascending
// sequence order — the deterministic read consumers use to recover gaps the
// stream reported. The opaque cursor names the last row of the previous page;
// resumption is by that row's sequence, so the walk is exact even when several
// events share a timestamp.
func (s *Events) ListMandateEvents(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (EventPage, error) {
	afterSeq, err := s.ResolveMandateEventCursor(ctx, orgID, mode, mandateID, after)
	if err != nil {
		return EventPage{}, err
	}
	rows, err := s.store.ListMandateEventsAsc(ctx, orgID, mode, mandateID, afterSeq, int32(limit+1))
	if err != nil {
		return EventPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e storage.Event) (time.Time, string) {
		return e.OccurredAt, e.ID
	})
	return EventPage{Events: page, HasMore: hasMore, NextCursor: next}, nil
}

// EventsAfter returns up to limit workspace events strictly after the
// (afterOccurred, afterID) position, ascending. This is the workspace stream's
// fetch: the caller remembers the last position it delivered and asks for what
// follows. A workspace has no single sequence across its mandates, so the position
// is the (occurred_at, id) cursor the list uses.
func (s *Events) EventsAfter(ctx context.Context, orgID, mode string, afterOccurred *time.Time, afterID *string, limit int32) ([]storage.Event, error) {
	return s.store.ListEventsAsc(ctx, orgID, mode, afterOccurred, afterID, limit)
}

// EventPosition resolves an event id to its (occurred_at, id) stream position
// within the caller's scope, for a workspace stream resuming from a
// Last-Event-ID. An id outside the scope reports storage.ErrNotFound.
func (s *Events) EventPosition(ctx context.Context, orgID, mode, eventID string) (time.Time, string, error) {
	event, err := s.store.GetEvent(ctx, eventID, orgID, mode)
	if err != nil {
		return time.Time{}, "", err
	}
	return event.OccurredAt, event.ID, nil
}

// ResolveEventCursor turns the workspace list cursor into the (occurred_at, id)
// position to resume after: no cursor means the beginning, and a cursor that
// does not decode is ErrInvalidCursor. The stream and the REST list share this
// so a cursor means the same thing on both reads. Unlike the per-mandate cursor
// it needs no lookup, because the workspace cursor already is this position.
func (s *Events) ResolveEventCursor(after string) (*time.Time, *string, error) {
	return decodeAfter(after)
}

// MandateEventsAfter returns up to limit of one mandate's events with sequence
// strictly greater than afterSeq, ascending. This is the stream's fetch: the
// caller remembers the last sequence it delivered and asks for what follows.
func (s *Events) MandateEventsAfter(ctx context.Context, orgID, mode, mandateID string, afterSeq int64, limit int32) ([]storage.Event, error) {
	return s.store.ListMandateEventsAsc(ctx, orgID, mode, mandateID, afterSeq, limit)
}

// MandateEventSequence resolves an event id to its sequence within the given
// mandate. An id that does not exist in the caller's scope — or names an event
// of a different mandate — reports storage.ErrNotFound, so a resume point can
// never cross a mandate boundary.
func (s *Events) MandateEventSequence(ctx context.Context, orgID, mode, mandateID, eventID string) (int64, error) {
	event, err := s.store.GetEvent(ctx, eventID, orgID, mode)
	if err != nil {
		return 0, err
	}
	if event.MandateID != mandateID {
		return 0, storage.ErrNotFound
	}
	return event.Sequence, nil
}

// ResolveMandateEventCursor turns the opaque list cursor into the sequence to
// resume after: no cursor means the beginning, and a cursor that decodes but
// names no event of this mandate is as invalid as one that does not decode
// (reported as ErrInvalidCursor). The SSE stream shares this resolution so a
// cursor means the same thing on both reads.
func (s *Events) ResolveMandateEventCursor(ctx context.Context, orgID, mode, mandateID, after string) (int64, error) {
	if after == "" {
		return 0, nil
	}
	_, afterID, err := decodeAfter(after)
	if err != nil {
		return 0, err
	}
	seq, err := s.MandateEventSequence(ctx, orgID, mode, mandateID, *afterID)
	if errors.Is(err, storage.ErrNotFound) {
		return 0, fmt.Errorf("%w: cursor names no event of this mandate", ErrInvalidCursor)
	}
	if err != nil {
		return 0, err
	}
	return seq, nil
}
