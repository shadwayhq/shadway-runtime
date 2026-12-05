package threads

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

const (
	// maxBodyBytes caps a message request. The message itself is at most
	// 12,000 characters; the rest is room for JSON escaping.
	maxBodyBytes = 64 << 10
	// writeTimeout bounds every frame write, so a reader that stops reading
	// is disconnected instead of pinning the handler. It reconnects with
	// Last-Event-ID and loses nothing.
	writeTimeout = 30 * time.Second
)

// Admitter applies the runtime's stream caps to a new long-lived stream. On
// refusal it has already written the error.
type Admitter func(w http.ResponseWriter, r *http.Request) (release func(), ok bool)

// Handlers serves the three streamed thread operations, which the generated
// server excludes because a stream is not one response.
type Handlers struct {
	s     *Service
	admit Admitter
}

// Handlers returns the stream handlers. admit may be nil for no stream caps.
func (s *Service) Handlers(admit Admitter) *Handlers {
	return &Handlers{s: s, admit: admit}
}

// Create serves POST /v1/threads.
func (h *Handlers) Create(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Message         *string `json:"message"`
		ClientMessageID *string `json:"client_message_id"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Message == nil || body.ClientMessageID == nil {
		writeError(w, r, invalidInput("", "message and client_message_id are required."))
		return
	}
	in := SendInput{Message: *body.Message, ClientMessageID: *body.ClientMessageID}
	reply, err := h.s.Create(r.Context(), p, in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	h.streamReply(w, r, reply)
}

// Send serves POST /v1/threads/{thread_id}/messages.
func (h *Handlers) Send(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	var body struct {
		Message          *string `json:"message"`
		ClientMessageID  *string `json:"client_message_id"`
		ExpectedRevision *int    `json:"expected_revision"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Message == nil || body.ClientMessageID == nil || body.ExpectedRevision == nil {
		writeError(w, r, invalidInput("", "message, client_message_id, and expected_revision are required."))
		return
	}
	in := SendInput{Message: *body.Message, ClientMessageID: *body.ClientMessageID, ExpectedRevision: *body.ExpectedRevision}
	reply, err := h.s.Send(r.Context(), p, r.PathValue("thread_id"), in)
	if err != nil {
		writeError(w, r, err)
		return
	}
	h.streamReply(w, r, reply)
}

// streamReply writes the saved thread, then the reply's events until it ends.
// Closing the connection ends only the stream; the reply keeps running and
// the thread stream picks it up.
func (h *Handlers) streamReply(w http.ResponseWriter, r *http.Request, reply *Reply) {
	defer reply.Close()
	out, ok := startStream(w)
	if !ok {
		return
	}
	if err := out.write(Event{ID: reply.Position, Type: eventThread, Data: reply.Thread}); err != nil {
		return
	}
	if reply.Replayed {
		_ = out.write(Event{ID: reply.Position, Type: eventDone, Data: replyDone{ReplyID: reply.ReplyID, Thread: reply.Thread}})
		return
	}
	for _, e := range reply.CatchUp {
		if err := out.write(e); err != nil {
			return
		}
	}
	heartbeat := time.NewTicker(h.s.limits.Heartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.s.streamsDone:
			return
		case <-heartbeat.C:
			if err := out.comment(); err != nil {
				return
			}
		case e, open := <-reply.Events():
			if !open {
				return
			}
			if e.replyID != reply.ReplyID {
				continue
			}
			if err := out.write(e); err != nil || e.final(reply.ReplyID) {
				return
			}
		}
	}
}

// Stream serves GET /v1/threads/{thread_id}/stream: every change to the
// thread, from any process. Changes made here arrive through the hub; a change
// another process made is noticed when its version NOTIFY wakes the stream (or
// on the backstop poll) and sent as a fresh snapshot.
func (h *Handlers) Stream(w http.ResponseWriter, r *http.Request) {
	p, ok := principal(w, r)
	if !ok {
		return
	}
	if h.admit != nil {
		release, ok := h.admit(w, r)
		if !ok {
			return
		}
		defer release()
	}
	ctx := r.Context()
	threadID := r.PathValue("thread_id")
	scope := Scope(p)
	// Subscribe before reading, so nothing that happens between the read
	// and the subscription is lost; at worst an event repeats the snapshot.
	// The same holds for the cross-process wake: a change another process
	// commits after this point wakes the stream rather than waiting for the
	// backstop poll.
	sub, position, replay, resumed, catchUp := h.s.hub.subscribe(threadID, r.Header.Get("Last-Event-ID"))
	defer sub.Close()
	var wake <-chan struct{}
	if h.s.deps.Waker != nil {
		var cancel func()
		wake, cancel = h.s.deps.Waker.Subscribe(wakehub.ThreadKey(threadID))
		defer cancel()
	}
	thread, version, err := h.s.get(ctx, scope, threadID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	out, ok := startStream(w)
	if !ok {
		return
	}
	if resumed {
		for _, e := range replay {
			if err := out.write(e); err != nil {
				return
			}
			version = max(version, e.version)
		}
	} else {
		if err := out.write(Event{ID: position, Type: eventThread, Data: thread}); err != nil {
			return
		}
		for _, e := range catchUp {
			if err := out.write(e); err != nil {
				return
			}
		}
	}

	poll := time.NewTicker(h.s.limits.StreamPoll)
	defer poll.Stop()
	heartbeat := time.NewTicker(h.s.limits.Heartbeat)
	defer heartbeat.Stop()
	quiet := time.Now()
	// refresh sends a fresh snapshot when another process saved a change this
	// stream has not shown. It reports false when the stream must end.
	refresh := func() bool {
		current, err := h.s.deps.Store.ThreadVersion(ctx, threadID)
		if err != nil {
			return false
		}
		if current <= version {
			return true
		}
		view, v, err := h.s.get(ctx, scope, threadID)
		if err != nil {
			return false
		}
		if err := out.write(Event{ID: h.s.hub.position(), Type: eventThread, Data: view, version: v}); err != nil {
			return false
		}
		version = v
		quiet = time.Now()
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.s.streamsDone:
			return
		case e, open := <-sub.Events():
			if !open {
				return
			}
			if err := out.write(e); err != nil {
				return
			}
			version = max(version, e.version)
			quiet = time.Now()
		case <-wake:
			if !refresh() {
				return
			}
		case <-poll.C:
			if !refresh() {
				return
			}
		case <-heartbeat.C:
			if time.Since(quiet) < h.s.limits.Heartbeat {
				continue
			}
			if err := out.comment(); err != nil {
				return
			}
			quiet = time.Now()
		}
	}
}

// sseWriter frames events onto one response.
type sseWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func startStream(w http.ResponseWriter) (*sseWriter, bool) {
	header := w.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	// The server's read deadline covers the whole request, and when it
	// passes Go cancels the request context; a stream reads nothing after
	// its body, so lift the deadline rather than end the stream at it.
	_ = rc.SetReadDeadline(time.Time{})
	if err := rc.Flush(); err != nil {
		return nil, false
	}
	return &sseWriter{w: w, rc: rc}, true
}

func (o *sseWriter) write(e Event) error {
	data, err := json.Marshal(struct {
		Type string `json:"type"`
		Data any    `json:"data"`
	}{e.Type, e.Data})
	if err != nil {
		return fmt.Errorf("threads: encode %s event: %w", e.Type, err)
	}
	_ = o.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := fmt.Fprintf(o.w, "id: %s\ndata: %s\n\n", e.ID, data); err != nil {
		return err
	}
	return o.rc.Flush()
}

// comment keeps an idle connection open through proxies without an event.
func (o *sseWriter) comment() error {
	_ = o.rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := io.WriteString(o.w, ": keep-alive\n\n"); err != nil {
		return err
	}
	return o.rc.Flush()
}

func principal(w http.ResponseWriter, r *http.Request) (reqctx.Principal, bool) {
	p, ok := reqctx.PrincipalFrom(r.Context())
	if !ok {
		apierror.Write(w, r, apierror.Internal(errors.New("threads: no authenticated principal in context")))
	}
	return p, ok
}

// decodeBody reads one strict JSON object: unknown fields and trailing data
// are refused, as the contract's additionalProperties: false requires.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return invalidInput("", "The request body is too large.")
		}
		return invalidInput("", "The request body could not be read.")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return invalidInput("", "The request body is not a valid JSON object for this operation.")
	}
	if decoder.More() {
		return invalidInput("", "The request body holds more than one JSON value.")
	}
	return nil
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	if wire, ok := WireError(err); ok {
		apierror.Write(w, r, wire)
		return
	}
	apierror.Write(w, r, apierror.Internal(err))
}
