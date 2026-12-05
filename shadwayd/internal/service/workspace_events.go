package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Workspace event types. The set is closed and mirrored by the contract's
// WorkspaceEventType enum; a producer naming anything else is a programming
// error caught by NewWorkspaceEvent.
const (
	WorkspaceEventCapabilityPublished = "capability.published"
	WorkspaceEventCapabilityArchived  = "capability.archived"
	WorkspaceEventCapabilityPromoted  = "capability.promoted"

	WorkspaceEventConnectionCreated = "connection.created"
	WorkspaceEventConnectionUpdated = "connection.updated"
	WorkspaceEventConnectionBroken  = "connection.broken"
	WorkspaceEventConnectionDeleted = "connection.deleted"

	WorkspaceEventAutomationCreated     = "automation.created"
	WorkspaceEventAutomationPaused      = "automation.paused"
	WorkspaceEventAutomationResumed     = "automation.resumed"
	WorkspaceEventAutomationCanceled    = "automation.canceled"
	WorkspaceEventAutomationAmended     = "automation.amended"
	WorkspaceEventAutomationEnded       = "automation.ended"
	WorkspaceEventAutomationNeedsFixing = "automation.needs_fixing"
	WorkspaceEventAutomationRenewalDue  = "automation.renewal_due"
)

// workspaceEventSubjects maps each type to the subject kind it concerns.
var workspaceEventSubjects = map[string]string{
	WorkspaceEventCapabilityPublished: storage.SubjectCapability,
	WorkspaceEventCapabilityArchived:  storage.SubjectCapability,
	WorkspaceEventCapabilityPromoted:  storage.SubjectCapability,

	WorkspaceEventConnectionCreated: storage.SubjectConnection,
	WorkspaceEventConnectionUpdated: storage.SubjectConnection,
	WorkspaceEventConnectionBroken:  storage.SubjectConnection,
	WorkspaceEventConnectionDeleted: storage.SubjectConnection,

	WorkspaceEventAutomationCreated:     storage.SubjectAutomation,
	WorkspaceEventAutomationPaused:      storage.SubjectAutomation,
	WorkspaceEventAutomationResumed:     storage.SubjectAutomation,
	WorkspaceEventAutomationCanceled:    storage.SubjectAutomation,
	WorkspaceEventAutomationAmended:     storage.SubjectAutomation,
	WorkspaceEventAutomationEnded:       storage.SubjectAutomation,
	WorkspaceEventAutomationNeedsFixing: storage.SubjectAutomation,
	WorkspaceEventAutomationRenewalDue:  storage.SubjectAutomation,
}

// WorkspaceEventTypes lists every workspace event type, sorted.
func WorkspaceEventTypes() []string {
	out := make([]string, 0, len(workspaceEventSubjects))
	for t := range workspaceEventSubjects {
		out = append(out, t)
	}
	slices.Sort(out)
	return out
}

// NewWorkspaceEvent builds a storage event input for a known type. Data is
// the type's public payload, secret-free by construction at the call site.
func NewWorkspaceEvent(typ, subjectID, dedupeKey string, data map[string]any, at time.Time) (storage.WorkspaceEventInput, error) {
	subject, ok := workspaceEventSubjects[typ]
	if !ok {
		return storage.WorkspaceEventInput{}, fmt.Errorf("service: unknown workspace event type %q", typ)
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return storage.WorkspaceEventInput{}, fmt.Errorf("service: encode workspace event %s: %w", typ, err)
	}
	return storage.WorkspaceEventInput{
		Type: typ, SubjectType: subject, SubjectID: subjectID, Data: raw,
		DedupeKey: dedupeKey, OccurredAt: at.UTC(),
	}, nil
}

// mustWorkspaceEvent is NewWorkspaceEvent for a constant type whose data is a
// plain map, where the only possible failures are programming errors. It
// returns no event rather than panicking, and the caller's change still
// commits; the unit tests hold every constant to the registry.
func mustWorkspaceEvent(typ, subjectID, dedupeKey string, data map[string]any, at time.Time) []storage.WorkspaceEventInput {
	ev, err := NewWorkspaceEvent(typ, subjectID, dedupeKey, data, at)
	if err != nil {
		return nil
	}
	return []storage.WorkspaceEventInput{ev}
}

// WorkspaceEvents is the read side of workspace events: the list, one event,
// and the stream source.
type WorkspaceEvents struct {
	store *storage.Store
}

// NewWorkspaceEvents builds the workspace event reads.
func NewWorkspaceEvents(store *storage.Store) *WorkspaceEvents { return &WorkspaceEvents{store: store} }

// WorkspaceEventPage is one page of events.
type WorkspaceEventPage struct {
	Events     []storage.WorkspaceEvent
	HasMore    bool
	NextCursor string
}

// List pages events newest first.
func (s *WorkspaceEvents) List(ctx context.Context, orgID, mode string, f storage.WorkspaceEventFilter, limit int, after string) (WorkspaceEventPage, error) {
	before, err := s.decodeCursor(after)
	if err != nil {
		return WorkspaceEventPage{}, err
	}
	rows, err := s.store.ListWorkspaceEvents(ctx, orgID, mode, f, int32(limit+1), before)
	if err != nil {
		return WorkspaceEventPage{}, err
	}
	out := WorkspaceEventPage{Events: rows}
	if len(rows) > limit {
		out.Events = rows[:limit]
		out.HasMore = true
		out.NextCursor = encodeKeyCursor("wev", strconv.FormatInt(out.Events[limit-1].Sequence, 10))
	}
	return out, nil
}

// Get reads one event.
func (s *WorkspaceEvents) Get(ctx context.Context, orgID, mode, id string) (storage.WorkspaceEvent, error) {
	return s.store.GetWorkspaceEvent(ctx, id, orgID, mode)
}

// After reads events oldest first after a sequence, for the stream.
func (s *WorkspaceEvents) After(ctx context.Context, orgID, mode string, afterSeq int64, limit int32) ([]storage.WorkspaceEvent, error) {
	return s.store.WorkspaceEventsAfter(ctx, orgID, mode, afterSeq, limit)
}

// Sequence resolves an event id (a stream's Last-Event-ID) to its sequence.
func (s *WorkspaceEvents) Sequence(ctx context.Context, orgID, mode, id string) (int64, error) {
	ev, err := s.store.GetWorkspaceEvent(ctx, id, orgID, mode)
	if err != nil {
		return 0, err
	}
	return ev.Sequence, nil
}

// ResolveCursor turns a cursor into the stream's resume sequence: the stream
// starts strictly after the event the cursor names.
func (s *WorkspaceEvents) ResolveCursor(after string) (int64, error) {
	seq, err := s.decodeCursor(after)
	if err != nil {
		return 0, err
	}
	return seq, nil
}

// Emit appends one event in its own transaction, for a producer whose change
// has already committed. The error is returned for the caller to log; the
// change it records stands either way.
func (s *WorkspaceEvents) Emit(ctx context.Context, orgID, mode, typ, subjectID, dedupeKey string, data map[string]any, at time.Time) error {
	ev, err := NewWorkspaceEvent(typ, subjectID, dedupeKey, data, at)
	if err != nil {
		return err
	}
	return s.store.AppendWorkspaceEvents(ctx, orgID, mode, ev)
}

func (s *WorkspaceEvents) decodeCursor(after string) (int64, error) {
	if after == "" {
		return 0, nil
	}
	raw, err := decodeKeyCursor(after, "wev")
	if err != nil {
		return 0, err
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq < 1 {
		return 0, fmt.Errorf("%w: workspace event cursor", ErrInvalidCursor)
	}
	return seq, nil
}
