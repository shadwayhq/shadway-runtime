// Package sse serves the mandate event stream: the one contract operation that
// is not one-request/one-response and is therefore hand-written rather than
// generated (see the gen package's exclusion note). The stream is a projection
// of the same events table the REST listings read, delivered in ascending
// mandate sequence order.
//
// Delivery model: at-least-once. The handler replays from the resume point the
// client names (Last-Event-ID header, then the `after` cursor, then the
// beginning), then follows the table. It re-reads the table when the process's
// LISTEN/NOTIFY hub says an event was appended for this stream, and on a slow
// backstop poll in case a notification was lost; with no hub it polls every
// second, as it always did. Consumers deduplicate by
// event id and recover gaps through the REST list — exactly what the contract
// tells them to do — so a dropped connection or a repeated event is never an
// integrity problem, only a retry.
package sse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/eventview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

// Defaults for the stream's pacing. The events table is always the source of
// truth; a wake only says when to read it. Without a waker a stream polls every
// second. With one, a stream reads as soon as an event commits and otherwise
// only on the backstop, which bounds the delay a lost notification can cause
// while keeping a thousand idle streams from issuing a thousand queries a
// second.
const (
	defaultPoll      = time.Second
	defaultBackstop  = 15 * time.Second
	defaultHeartbeat = 15 * time.Second
	// writeTimeout bounds every frame write. A client that stops reading long
	// enough to fill the socket buffer gets disconnected instead of pinning a
	// handler goroutine — it can reconnect with Last-Event-ID and lose nothing.
	writeTimeout = 30 * time.Second
	// batchLimit bounds one fetch, so a stream replaying a long history holds
	// one page in memory at a time, never the whole backlog.
	batchLimit = 100
)

// MandateReader proves a mandate exists in the caller's scope before the
// stream opens. Satisfied by service.Mandates.
type MandateReader interface {
	Mandate(ctx context.Context, orgID, mode, id string) (storage.Mandate, error)
}

// EventSource reads the stream's events and resolves resume points, for both the
// per-mandate stream (keyed on the per-mandate sequence) and the workspace stream
// (keyed on the (occurred_at, id) cursor the list uses). Satisfied by
// service.Events.
type EventSource interface {
	MandateEventsAfter(ctx context.Context, orgID, mode, mandateID string, afterSeq int64, limit int32) ([]storage.Event, error)
	MandateEventSequence(ctx context.Context, orgID, mode, mandateID, eventID string) (int64, error)
	ResolveMandateEventCursor(ctx context.Context, orgID, mode, mandateID, after string) (int64, error)

	EventsAfter(ctx context.Context, orgID, mode string, afterOccurred *time.Time, afterID *string, limit int32) ([]storage.Event, error)
	EventPosition(ctx context.Context, orgID, mode, eventID string) (time.Time, string, error)
	ResolveEventCursor(after string) (*time.Time, *string, error)
}

// Waker wakes a stream when something it follows may have changed. wake
// receives a coalesced signal; cancel ends the subscription. Satisfied by
// *wakehub.Hub.
type Waker interface {
	Subscribe(key string) (wake <-chan struct{}, cancel func())
}

// Handler streams one mandate's events. It expects to run behind the auth
// middleware (it reads the principal from the request context) and OUTSIDE the
// request-timeout middleware — a stream is supposed to outlive 30 seconds.
type Handler struct {
	mandates  MandateReader
	events    EventSource
	log       *slog.Logger
	poll      time.Duration
	heartbeat time.Duration
	waker     Waker

	// conns caps concurrent open streams per org, per key, and per instance, so
	// one tenant cannot exhaust the connection budget.
	conns *connLimiter

	// stop ends every open stream at graceful shutdown. http.Server.Shutdown
	// waits for active handlers, so without this signal a single connected
	// client would hold the whole drain until the shutdown deadline killed it.
	stop     chan struct{}
	stopOnce sync.Once
}

// Deps are the handler's collaborators. Poll and Heartbeat default when zero;
// tests shorten them to keep streaming assertions fast. Waker is optional: with
// it, Poll is only the backstop (default 15s) behind notification wakes; without
// it, Poll is the follow interval (default 1s).
type Deps struct {
	Mandates  MandateReader
	Events    EventSource
	Logger    *slog.Logger
	Waker     Waker
	Poll      time.Duration
	Heartbeat time.Duration

	// MaxConnsPerOrg, MaxConnsPerKey, and MaxConnsTotal cap concurrent open
	// streams. A zero on any dimension leaves it unlimited.
	MaxConnsPerOrg int
	MaxConnsPerKey int
	MaxConnsTotal  int
}

// New builds the stream handler.
func New(d Deps) *Handler {
	h := &Handler{
		mandates:  d.Mandates,
		events:    d.Events,
		log:       d.Logger,
		poll:      d.Poll,
		heartbeat: d.Heartbeat,
		waker:     d.Waker,
		conns: newConnLimiter(connLimits{
			PerOrg: d.MaxConnsPerOrg, PerKey: d.MaxConnsPerKey, Total: d.MaxConnsTotal,
		}),
		stop: make(chan struct{}),
	}
	if h.poll <= 0 {
		h.poll = defaultPoll
		if h.waker != nil {
			h.poll = defaultBackstop
		}
	}
	if h.heartbeat <= 0 {
		h.heartbeat = defaultHeartbeat
	}
	return h
}

// Shutdown ends every open stream. Safe to call more than once; register it
// with the HTTP server's shutdown hook so streams drain instead of holding it.
func (h *Handler) Shutdown() {
	h.stopOnce.Do(func() { close(h.stop) })
}

// Admit counts another kind of long-lived stream (a thread stream) against
// the same caps as the event streams, so one tenant's open streams share one
// budget whatever they follow. On refusal it has already written the error;
// on admission the caller must call release when the stream ends.
func (h *Handler) Admit(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	p, found := reqctx.PrincipalFrom(r.Context())
	if !found {
		apierror.Write(w, r, fmt.Errorf("sse: no authenticated principal in context"))
		return nil, false
	}
	release, ok = h.conns.acquire(p.OrgID, p.CredentialID)
	if !ok {
		writeStreamAtCapacity(w, r)
	}
	return release, ok
}

// ServeHTTP validates the request, replays from the resume point, then follows
// the mandate's event stream until the client leaves or the server drains.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := reqctx.PrincipalFrom(ctx)
	if !ok {
		apierror.Write(w, r, fmt.Errorf("sse: no authenticated principal in context"))
		return
	}
	release, ok := h.conns.acquire(p.OrgID, p.CredentialID)
	if !ok {
		writeStreamAtCapacity(w, r)
		return
	}
	defer release()

	mandateID := r.PathValue("mandate_id")
	if _, err := h.mandates.Mandate(ctx, p.OrgID, p.Mode, mandateID); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			apierror.Write(w, r, apierror.New(apierror.CodeResourceMissing, "No such mandate."))
			return
		}
		apierror.Write(w, r, apierror.Internal(err))
		return
	}
	lastSeq, err := h.resumePoint(ctx, p.OrgID, p.Mode, mandateID, r)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		// The writer cannot stream (a misassembled middleware chain would hide
		// Flush); nothing useful can be delivered on this connection.
		h.log.Error("sse: response writer cannot flush", "error", err)
		return
	}

	h.follow(ctx, w, rc, p.OrgID, p.Mode, mandateID, lastSeq)
}

// ServeWorkspace streams every event in the caller's workspace, ordered by
// occurrence. It shares the frame, heartbeat, and drain machinery with the
// per-mandate stream; only the resume key differs: the (occurred_at, id) cursor
// the workspace list uses, because a workspace has no single sequence across its
// mandates. Like ServeHTTP it runs behind the auth middleware and outside the
// request timeout.
func (h *Handler) ServeWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := reqctx.PrincipalFrom(ctx)
	if !ok {
		apierror.Write(w, r, fmt.Errorf("sse: no authenticated principal in context"))
		return
	}
	release, ok := h.conns.acquire(p.OrgID, p.CredentialID)
	if !ok {
		writeStreamAtCapacity(w, r)
		return
	}
	defer release()

	afterOccurred, afterID, err := h.workspaceResumePoint(ctx, p.OrgID, p.Mode, r)
	if err != nil {
		apierror.Write(w, r, err)
		return
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		h.log.Error("sse: response writer cannot flush", "error", err)
		return
	}

	h.followWorkspace(ctx, w, rc, p.OrgID, p.Mode, afterOccurred, afterID)
}

// followWorkspace streams workspace events after the (afterOccurred, afterID)
// position. The fetch closure reads the running position and advance moves it;
// runStream owns the loop shared with the mandate stream.
func (h *Handler) followWorkspace(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, orgID, mode string, afterOccurred *time.Time, afterID *string) {
	h.runStream(ctx, w, rc, mode, "workspace "+orgID, wakehub.WorkspaceEventsKey(orgID, mode),
		func(ctx context.Context) ([]storage.Event, error) {
			return h.events.EventsAfter(ctx, orgID, mode, afterOccurred, afterID, batchLimit)
		},
		func(event storage.Event) {
			occurred := event.OccurredAt
			id := event.ID
			afterOccurred = &occurred
			afterID = &id
		},
	)
}

// workspaceResumePoint picks where the workspace stream starts: strictly after
// the event named by Last-Event-ID, else after the `after` cursor, else the
// beginning of the workspace's history. The error returned is already a wire
// error.
func (h *Handler) workspaceResumePoint(ctx context.Context, orgID, mode string, r *http.Request) (*time.Time, *string, error) {
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" {
		occurred, id, err := h.events.EventPosition(ctx, orgID, mode, lastID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, nil, apierror.New(apierror.CodeInvalidParameter,
					"Last-Event-ID names no event of this workspace.").WithParam("Last-Event-ID")
			}
			return nil, nil, apierror.Internal(err)
		}
		return &occurred, &id, nil
	}
	// The `after` cursor is the same opaque token the workspace REST list issues,
	// resolved through the same service definition, so a cursor means one thing on
	// both reads.
	if after := r.URL.Query().Get("after"); after != "" {
		occurred, id, err := h.events.ResolveEventCursor(after)
		if err != nil {
			if errors.Is(err, service.ErrInvalidCursor) {
				return nil, nil, apierror.New(apierror.CodeInvalidParameter,
					"The pagination cursor is not valid.").WithParam("after")
			}
			return nil, nil, apierror.Internal(err)
		}
		return occurred, id, nil
	}
	return nil, nil, nil
}

// resumePoint picks where the stream starts: strictly after the event named by
// Last-Event-ID (the header a reconnecting SSE client sends automatically),
// else after the `after` cursor, else the beginning of the mandate's history.
// The error returned is already a wire error.
func (h *Handler) resumePoint(ctx context.Context, orgID, mode, mandateID string, r *http.Request) (int64, error) {
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" {
		seq, err := h.events.MandateEventSequence(ctx, orgID, mode, mandateID, lastID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return 0, apierror.New(apierror.CodeInvalidParameter,
					"Last-Event-ID names no event of this mandate.").WithParam("Last-Event-ID")
			}
			return 0, apierror.Internal(err)
		}
		return seq, nil
	}
	// The `after` cursor is the same opaque token the REST list issues, and it
	// resolves through the same service definition, so a cursor means one
	// thing on both reads.
	if after := r.URL.Query().Get("after"); after != "" {
		seq, err := h.events.ResolveMandateEventCursor(ctx, orgID, mode, mandateID, after)
		if err != nil {
			if errors.Is(err, service.ErrInvalidCursor) {
				return 0, apierror.New(apierror.CodeInvalidParameter,
					"The pagination cursor is not valid.").WithParam("after")
			}
			return 0, apierror.Internal(err)
		}
		return seq, nil
	}
	return 0, nil
}

// follow streams one mandate's events after lastSeq. The fetch closure reads the
// running sequence and advance moves it; runStream owns the drain/heartbeat/poll
// loop that is identical for both streams.
func (h *Handler) follow(ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, orgID, mode, mandateID string, lastSeq int64) {
	h.runStream(ctx, w, rc, mode, "mandate "+mandateID, wakehub.MandateEventsKey(orgID, mode, mandateID),
		func(ctx context.Context) ([]storage.Event, error) {
			return h.events.MandateEventsAfter(ctx, orgID, mode, mandateID, lastSeq, batchLimit)
		},
		func(event storage.Event) { lastSeq = event.Sequence },
	)
}

// runStream is the streaming loop shared by the mandate and workspace streams:
// drain everything fetch returns (advancing the caller's cursor per event), then
// wait for a wake on key or the poll tick, heartbeating through quiet stretches
// so intermediaries keep the connection alive. fetch returns the next batch
// after the caller's current position; advance moves that position as each
// event is delivered. It returns when the client disconnects, the server drains,
// or a read or write fails. label names the stream in logs only.
func (h *Handler) runStream(
	ctx context.Context, w http.ResponseWriter, rc *http.ResponseController,
	mode, label, key string,
	fetch func(context.Context) ([]storage.Event, error),
	advance func(storage.Event),
) {
	// Subscribe before the first fetch: an event committed between that read and
	// the subscription would otherwise wait for the backstop.
	var wake <-chan struct{}
	if h.waker != nil {
		var cancel func()
		wake, cancel = h.waker.Subscribe(key)
		defer cancel()
	}
	poll := time.NewTicker(h.poll)
	defer poll.Stop()
	heartbeat := time.NewTicker(h.heartbeat)
	defer heartbeat.Stop()
	lastActivity := time.Now()

	for {
		for {
			batch, err := fetch(ctx)
			if err != nil {
				// Mid-stream there is no error envelope left to send; end the
				// stream and let the client reconnect with Last-Event-ID.
				h.log.Error("sse: fetch events", "stream", label, "error", err)
				return
			}
			for _, event := range batch {
				if err := writeEvent(w, rc, event, mode); err != nil {
					h.log.Info("sse: client write failed, closing stream",
						"stream", label, "error", err)
					return
				}
				advance(event)
				lastActivity = time.Now()
			}
			// A full batch means a backlog: keep draining before sleeping.
			if len(batch) < batchLimit {
				break
			}
		}

		var ok bool
		lastActivity, ok = h.waitForRead(ctx, w, rc, label, wake, poll.C, heartbeat.C, lastActivity)
		if !ok {
			return
		}
	}
}

// waitForRead blocks until the stream should read again (a wake or the poll
// tick), writing heartbeat comments through quiet stretches meanwhile. It
// returns the updated last-activity time, and false when the stream must end:
// the client left, the server is draining, or a heartbeat write failed.
func (h *Handler) waitForRead(
	ctx context.Context, w http.ResponseWriter, rc *http.ResponseController, label string,
	wake <-chan struct{}, poll, heartbeat <-chan time.Time, lastActivity time.Time,
) (time.Time, bool) {
	for {
		select {
		case <-ctx.Done():
			return lastActivity, false
		case <-h.stop:
			return lastActivity, false
		case <-wake:
			return lastActivity, true
		case <-poll:
			return lastActivity, true
		case <-heartbeat:
			if time.Since(lastActivity) < h.heartbeat {
				continue
			}
			if err := writeComment(w, rc); err != nil {
				h.log.Info("sse: heartbeat write failed, closing stream",
					"stream", label, "error", err)
				return lastActivity, false
			}
			lastActivity = time.Now()
		}
	}
}

// writeEvent sends one SSE frame: the event id (which reconnect echoes back as
// Last-Event-ID) and the same Event JSON the REST read returns.
func writeEvent(w http.ResponseWriter, rc *http.ResponseController, event storage.Event, mode string) error {
	view, err := eventview.Project(event, mode)
	if err != nil {
		return fmt.Errorf("project event %s: %w", event.ID, err)
	}
	data, err := json.Marshal(view)
	if err != nil {
		return fmt.Errorf("encode event %s: %w", event.ID, err)
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(w, "id: %s\ndata: %s\n\n", event.ID, data); err != nil {
		return err
	}
	return rc.Flush()
}

// writeComment sends an SSE comment — invisible to the consumer's event
// callbacks, but enough traffic to keep proxies and the client's socket alive.
func writeComment(w http.ResponseWriter, rc *http.ResponseController) error {
	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
		return err
	}
	return rc.Flush()
}
