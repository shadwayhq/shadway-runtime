package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// recordingURLTTL bounds a recording link. A page plays and seeks with it for
// a call's length; a stale page asks again.
const recordingURLTTL = 2 * time.Hour

// maxNoteLength bounds a note to Shadway, matching the store's check.
const maxNoteLength = 500

// Errors the call controls report beyond not-found.
var (
	// ErrCallNotLive: the call already ended, or has not connected yet.
	ErrCallNotLive = errors.New("service: call is not live")
	// ErrCallTakenOver: a person took the call over, so Shadway no longer
	// hears notes and the call cannot be taken over again.
	ErrCallTakenOver = errors.New("service: call was taken over")
	// ErrCallsUnavailable: the deployment has no phone provider.
	ErrCallsUnavailable = errors.New("service: calls unavailable")
	// ErrRecordingUnavailable: the call has no stored recording (not kept,
	// still being copied, deleted, or no bucket configured).
	ErrRecordingUnavailable = errors.New("service: recording unavailable")
	// ErrCallSensitive: the call carries a protected value, so its audio is not
	// shown.
	ErrCallSensitive = errors.New("service: call handles a protected value")
	// ErrCallNoteInvalid: a note was empty or too long.
	ErrCallNoteInvalid = errors.New("service: note must be 1 to 500 characters")
)

// Calls is the use-case layer behind /v1/calls: read a workspace's calls and
// their transcripts, hand out recording links, and let a person act on a live
// call. Reads answer from storage. Live controls go to the vendor through
// monitor, which is nil when the deployment has no phone provider.
type Calls struct {
	store   *storage.Store
	monitor phone.Monitor
	objects objectstore.Store
	clock   shadway.Clock
	log     *slog.Logger
}

// NewCalls builds the service. monitor and objects may be nil.
func NewCalls(store *storage.Store, monitor phone.Monitor, objects objectstore.Store, clock shadway.Clock, log *slog.Logger) *Calls {
	if log == nil {
		log = slog.Default()
	}
	return &Calls{store: store, monitor: monitor, objects: objects, clock: clock, log: log}
}

// CallPage is one page of calls.
type CallPage struct {
	Calls      []storage.Call
	HasMore    bool
	NextCursor string
}

// List pages a workspace's calls newest first.
func (s *Calls) List(ctx context.Context, orgID, mode string, f storage.CallFilter, limit int, after string) (CallPage, error) {
	afterAt, afterID, err := decodeAfter(after)
	if err != nil {
		return CallPage{}, err
	}
	f.BeforeAt = afterAt
	if afterID != nil {
		f.BeforeID = *afterID
	}
	rows, err := s.store.ListCalls(ctx, orgID, mode, f, limit+1)
	if err != nil {
		return CallPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(c storage.Call) (time.Time, string) {
		return c.AttemptedAt, c.ID
	})
	return CallPage{Calls: page, HasMore: hasMore, NextCursor: next}, nil
}

// CallDetail is a call with everything its page shows.
type CallDetail struct {
	Call       storage.Call
	Objective  string
	Transcript storage.CallTranscript
	Notes      []storage.CallNote
}

// Get reads one call with its transcript, notes and objective.
func (s *Calls) Get(ctx context.Context, orgID, mode, id string) (CallDetail, error) {
	call, err := s.store.GetCall(ctx, orgID, mode, id)
	if err != nil {
		return CallDetail{}, err
	}
	return s.detail(ctx, call)
}

// Version is the cheap change marker a live stream compares before reading
// the whole call again.
func (s *Calls) Version(ctx context.Context, orgID, mode, id string) (string, error) {
	call, err := s.store.GetCall(ctx, orgID, mode, id)
	if err != nil {
		return "", err
	}
	transcript, err := s.store.GetCallTranscript(ctx, call.OperationID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", call.UpdatedAt.UnixNano(), transcript.Version), nil
}

func (s *Calls) detail(ctx context.Context, call storage.Call) (CallDetail, error) {
	d := CallDetail{Call: call}
	var err error
	if d.Transcript, err = s.store.GetCallTranscript(ctx, call.OperationID); err != nil {
		return CallDetail{}, err
	}
	if d.Notes, err = s.store.ListCallNotes(ctx, call); err != nil {
		return CallDetail{}, err
	}
	if call.RootOperationID != "" {
		op, err := s.store.GetOperation(ctx, call.RootOperationID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return CallDetail{}, err
		}
		d.Objective = op.Objective
	}
	return d, nil
}

// RecordingLink is a short-lived link to a call's recording.
type RecordingLink struct {
	URL       string
	ExpiresAt time.Time
}

// Recording returns a short-lived link to a call's stored recording. The link
// points at the workspace's own copy, never the vendor's.
func (s *Calls) Recording(ctx context.Context, orgID, mode, id string, download bool) (RecordingLink, error) {
	call, err := s.store.GetCall(ctx, orgID, mode, id)
	if err != nil {
		return RecordingLink{}, err
	}
	if call.RecordingStatus != storage.RecordingStored || call.RecordingKey == "" || s.objects == nil {
		return RecordingLink{}, ErrRecordingUnavailable
	}
	filename := ""
	if download {
		filename = "call-" + call.ID + recordingExt(call.RecordingKey)
	}
	url, err := s.objects.SignedURL(ctx, call.RecordingKey, recordingURLTTL, filename)
	if err != nil {
		return RecordingLink{}, fmt.Errorf("service: sign recording of %s: %w", call.ID, err)
	}
	return RecordingLink{URL: url, ExpiresAt: s.clock.Now().UTC().Add(recordingURLTTL)}, nil
}

// AddNote passes Shadway a private note on a live call. The note is stored
// first, so it shows on the page even if the vendor is slow; Shadway hears it
// before its next turn and works it in, framed as coming from the person.
func (s *Calls) AddNote(ctx context.Context, orgID, mode, actorID, authorName, id, body string) (storage.CallNote, error) {
	body = strings.TrimSpace(body)
	if body == "" || len([]rune(body)) > maxNoteLength {
		return storage.CallNote{}, ErrCallNoteInvalid
	}
	call, err := s.liveCall(ctx, orgID, mode, id)
	if err != nil {
		return storage.CallNote{}, err
	}
	if call.TakenOverBy != "" {
		return storage.CallNote{}, ErrCallTakenOver
	}
	note, err := s.store.AddCallNote(ctx, call, actorID, body, s.offset(call))
	if err != nil {
		return storage.CallNote{}, err
	}
	if err := s.monitor.Note(ctx, call.ProviderCallID, noteContext(authorName, body)); err != nil {
		if s.monitor.NotFound(err) {
			return storage.CallNote{}, ErrCallNotLive
		}
		return storage.CallNote{}, fmt.Errorf("service: deliver note on %s: %w", call.ID, err)
	}
	if err := s.store.MarkCallNoteDelivered(ctx, note.ID); err != nil {
		s.log.WarnContext(ctx, "calls: note delivered but not stamped", "call", call.ID, "note", note.ID, "err", err)
	}
	now := s.clock.Now().UTC()
	note.DeliveredAt = &now
	return note, nil
}

// noteContext frames a person's note for the agent: it comes from the client's
// side, it is not for the other party to hear verbatim, and the agent should
// work it in when it fits rather than interrupt.
func noteContext(author, body string) string {
	from := "Your client"
	if author != "" {
		from = author + ", on your client's side,"
	}
	return from + " sent you a private note during this call: \"" + body +
		"\". Act on it at a natural point in the conversation. Don't read it out or say you got a note."
}

// Listen opens a receive-only audio session on a live call for the browser.
// The descriptor holds a token scoped to this call, never the vendor key.
func (s *Calls) Listen(ctx context.Context, orgID, mode, actorID, id string) (json.RawMessage, error) {
	call, err := s.liveCall(ctx, orgID, mode, id)
	if err != nil {
		return nil, err
	}
	if call.Sensitive {
		// The audio would carry the protected value the call handles.
		return nil, ErrCallSensitive
	}
	session, err := s.monitor.Listen(ctx, call.ProviderCallID)
	if err != nil {
		if s.monitor.NotFound(err) {
			return nil, ErrCallNotLive
		}
		return nil, fmt.Errorf("service: listen to %s: %w", call.ID, err)
	}
	s.log.InfoContext(ctx, "calls: listening", "call", call.ID, "actor_id", actorID)
	// The browser SDK addresses the call's media by the provider's call id, so
	// the session carries it. It is an identifier, not a credential: acting on
	// the call still takes the server's key.
	var fields map[string]any
	if err := json.Unmarshal(session, &fields); err != nil {
		return nil, fmt.Errorf("service: read listen session for %s: %w", call.ID, err)
	}
	fields["call_id"] = call.ProviderCallID
	return json.Marshal(fields)
}

// TakeOver hands a live call from Shadway to the person listening. The vendor
// goes first: a stamp without a take-over would claim something that did not
// happen.
func (s *Calls) TakeOver(ctx context.Context, orgID, mode, actorID, id, participantID string) (storage.Call, error) {
	call, err := s.liveCall(ctx, orgID, mode, id)
	if err != nil {
		return storage.Call{}, err
	}
	if call.TakenOverBy != "" {
		return storage.Call{}, ErrCallTakenOver
	}
	if strings.TrimSpace(participantID) == "" {
		return storage.Call{}, fmt.Errorf("%w: listen first", ErrCallNotLive)
	}
	if err := s.monitor.TakeOver(ctx, call.ProviderCallID, participantID); err != nil {
		if s.monitor.NotFound(err) {
			return storage.Call{}, ErrCallNotLive
		}
		return storage.Call{}, fmt.Errorf("service: take over %s: %w", call.ID, err)
	}
	if _, err := s.store.SetCallTakenOver(ctx, call, actorID); err != nil {
		return storage.Call{}, err
	}
	return s.store.GetCall(ctx, orgID, mode, id)
}

// End hangs up a live call for everyone. Only this call ends; its job goes on.
func (s *Calls) End(ctx context.Context, orgID, mode, actorID, id string) (storage.Call, error) {
	call, err := s.liveCall(ctx, orgID, mode, id)
	if err != nil {
		return storage.Call{}, err
	}
	if err := s.monitor.Stop(ctx, call.ProviderCallID); err != nil && !s.monitor.NotFound(err) {
		return storage.Call{}, fmt.Errorf("service: end %s: %w", call.ID, err)
	}
	if err := s.store.SetCallEndedBy(ctx, call, actorID); err != nil {
		return storage.Call{}, err
	}
	return s.store.GetCall(ctx, orgID, mode, id)
}

// liveCall reads a call a person wants to act on and checks it can be acted
// on now.
func (s *Calls) liveCall(ctx context.Context, orgID, mode, id string) (storage.Call, error) {
	if s.monitor == nil {
		return storage.Call{}, ErrCallsUnavailable
	}
	call, err := s.store.GetCall(ctx, orgID, mode, id)
	if err != nil {
		return storage.Call{}, err
	}
	if !call.Live() || call.ProviderCallID == "" || call.EndedAt != nil {
		return storage.Call{}, ErrCallNotLive
	}
	return call, nil
}

// offset is how far into the call it is now, for placing a note on the
// transcript.
func (s *Calls) offset(call storage.Call) *int32 {
	if call.StartedAt == nil {
		return nil
	}
	ms := s.clock.Now().Sub(*call.StartedAt).Milliseconds()
	if ms < 0 {
		return nil
	}
	at := int32(min(ms, 1<<31-1))
	return &at
}

func recordingExt(key string) string {
	if i := strings.LastIndexByte(key, '.'); i >= 0 {
		return key[i:]
	}
	return ""
}
