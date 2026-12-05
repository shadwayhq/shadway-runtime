package sse

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	testOrg     = "org_test"
	testMandate = "mnd_test"
)

// fakeMandates knows one mandate in one scope.
type fakeMandates struct{}

func (fakeMandates) Mandate(_ context.Context, orgID, mode, id string) (storage.Mandate, error) {
	if orgID == testOrg && mode == "test" && id == testMandate {
		return storage.Mandate{ID: id, OrgID: orgID, Mode: mode}, nil
	}
	return storage.Mandate{}, storage.ErrNotFound
}

// fakeEvents is an in-memory, append-only event log for one scope. Cursor
// resolution accepts the literal "cursor-of:<event id>" and rejects anything
// else, standing in for the service's opaque-token decode.
type fakeEvents struct {
	mu     sync.Mutex
	events []storage.Event
}

func (f *fakeEvents) append(seq int64) storage.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	e := storage.Event{
		ID: fmt.Sprintf("evt_%03d", seq), OrgID: testOrg, Mode: "test",
		MandateID: testMandate, Sequence: seq, Type: "mandate.status_changed",
		Data:       []byte(fmt.Sprintf(`{"n":%d}`, seq)),
		OccurredAt: time.Date(2026, 8, 18, 12, 0, int(seq), 0, time.UTC),
	}
	f.events = append(f.events, e)
	return e
}

func (f *fakeEvents) MandateEventsAfter(_ context.Context, orgID, mode, mandateID string, afterSeq int64, limit int32) ([]storage.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []storage.Event
	for _, e := range f.events {
		if e.OrgID == orgID && e.Mode == mode && e.MandateID == mandateID &&
			e.Sequence > afterSeq && int32(len(out)) < limit {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeEvents) MandateEventSequence(_ context.Context, orgID, mode, mandateID, eventID string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e.OrgID == orgID && e.Mode == mode && e.MandateID == mandateID && e.ID == eventID {
			return e.Sequence, nil
		}
	}
	return 0, storage.ErrNotFound
}

func (f *fakeEvents) ResolveMandateEventCursor(ctx context.Context, orgID, mode, mandateID, after string) (int64, error) {
	id, ok := strings.CutPrefix(after, "cursor-of:")
	if !ok {
		return 0, fmt.Errorf("%w: fake cursor", service.ErrInvalidCursor)
	}
	return f.MandateEventSequence(ctx, orgID, mode, mandateID, id)
}

func (f *fakeEvents) EventsAfter(_ context.Context, orgID, mode string, afterOccurred *time.Time, afterID *string, limit int32) ([]storage.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []storage.Event
	for _, e := range f.events {
		if e.OrgID != orgID || e.Mode != mode {
			continue
		}
		if afterOccurred != nil && !positionAfter(e, *afterOccurred, *afterID) {
			continue
		}
		if int32(len(out)) >= limit {
			break
		}
		out = append(out, e)
	}
	return out, nil
}

func (f *fakeEvents) EventPosition(_ context.Context, orgID, mode, eventID string) (time.Time, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e.OrgID == orgID && e.Mode == mode && e.ID == eventID {
			return e.OccurredAt, e.ID, nil
		}
	}
	return time.Time{}, "", storage.ErrNotFound
}

func (f *fakeEvents) ResolveEventCursor(after string) (*time.Time, *string, error) {
	id, ok := strings.CutPrefix(after, "cursor-of:")
	if !ok {
		return nil, nil, fmt.Errorf("%w: fake cursor", service.ErrInvalidCursor)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e.ID == id {
			occ, eid := e.OccurredAt, e.ID
			return &occ, &eid, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: fake cursor", service.ErrInvalidCursor)
}

// positionAfter reports whether e sorts strictly after the (occurred, id) keyset
// — the workspace stream's ascending order.
func positionAfter(e storage.Event, occurred time.Time, id string) bool {
	if e.OccurredAt.After(occurred) {
		return true
	}
	return e.OccurredAt.Equal(occurred) && e.ID > id
}

// streamHarness mounts the handler the way the app does — pattern route with
// the principal already on the context — with test-fast pacing.
type streamHarness struct {
	handler *Handler
	events  *fakeEvents
	server  *httptest.Server
}

func newStreamHarness(t *testing.T) *streamHarness {
	t.Helper()
	events := &fakeEvents{}
	handler := New(Deps{
		Mandates: fakeMandates{}, Events: events,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:   5 * time.Millisecond, Heartbeat: 50 * time.Millisecond,
	})
	withPrincipal := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p := reqctx.Principal{OrgID: testOrg, Mode: "test"}
			next(w, r.WithContext(reqctx.WithPrincipal(r.Context(), p)))
		}
	}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/mandates/{mandate_id}/events/stream", withPrincipal(handler.ServeHTTP))
	mux.Handle("GET /v1/events/stream", withPrincipal(handler.ServeWorkspace))
	server := httptest.NewServer(mux)
	h := &streamHarness{handler: handler, events: events, server: server}
	t.Cleanup(server.Close)
	t.Cleanup(handler.Shutdown)
	return h
}

// open starts a stream request and returns the response plus a reader over it.
func (h *streamHarness) open(t testing.TB, path string, headers map[string]string) (*http.Response, *bufio.Reader) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

// frame is one parsed SSE message.
type frame struct {
	id      string
	event   string
	data    string
	comment string
}

// readFrame reads lines until one blank line closes a frame. It fails the test
// if the stream ends first.
func readFrame(t testing.TB, r *bufio.Reader) frame {
	t.Helper()
	var f frame
	seen := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended mid-frame: %v (got %+v)", err, f)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "" && seen:
			return f
		case line == "":
		case strings.HasPrefix(line, "id: "):
			f.id, seen = strings.TrimPrefix(line, "id: "), true
		case strings.HasPrefix(line, "event: "):
			f.event, seen = strings.TrimPrefix(line, "event: "), true
		case strings.HasPrefix(line, "data: "):
			f.data, seen = strings.TrimPrefix(line, "data: "), true
		case strings.HasPrefix(line, ": "):
			f.comment, seen = strings.TrimPrefix(line, ": "), true
		default:
			t.Fatalf("unexpected stream line %q", line)
		}
	}
}

func streamPath() string { return "/v1/mandates/" + testMandate + "/events/stream" }

// TestStreamReplaysThenFollows proves the core delivery promise: history first
// (ascending sequence), then events appended while the stream is open, each
// frame carrying the event id and the public Event JSON.
func TestStreamReplaysThenFollows(t *testing.T) {
	h := newStreamHarness(t)
	h.events.append(1)
	h.events.append(2)

	resp, r := h.open(t, streamPath(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}

	for want := int64(1); want <= 2; want++ {
		f := readFrame(t, r)
		var ev struct {
			Id       string `json:"id"`
			Object   string `json:"object"`
			Sequence int64  `json:"sequence"`
			Mandate  string `json:"mandate"`
		}
		if err := json.Unmarshal([]byte(f.data), &ev); err != nil {
			t.Fatalf("frame data is not JSON: %v (%q)", err, f.data)
		}
		if ev.Sequence != want || ev.Object != "event" || ev.Mandate != testMandate {
			t.Errorf("frame = %+v, want sequence %d on %s", ev, want, testMandate)
		}
		if f.id != ev.Id {
			t.Errorf("sse id %q != event id %q", f.id, ev.Id)
		}
	}

	// An event appended while the stream is open is delivered by the follow loop.
	live := h.events.append(3)
	f := readFrame(t, r)
	if f.id != live.ID {
		t.Errorf("live frame id = %q, want %q", f.id, live.ID)
	}
}

// TestStreamResumesAfterLastEventID proves the reconnect contract: the header
// names the last delivered event and the stream restarts strictly after it.
func TestStreamResumesAfterLastEventID(t *testing.T) {
	h := newStreamHarness(t)
	first := h.events.append(1)
	h.events.append(2)

	_, r := h.open(t, streamPath(), map[string]string{"Last-Event-ID": first.ID})
	if f := readFrame(t, r); f.id != "evt_002" {
		t.Errorf("first frame after resume = %q, want evt_002", f.id)
	}
}

// TestStreamResumesAfterCursor proves the `after` query parameter resumes the
// same way a REST page walk would.
func TestStreamResumesAfterCursor(t *testing.T) {
	h := newStreamHarness(t)
	first := h.events.append(1)
	h.events.append(2)

	_, r := h.open(t, streamPath()+"?after=cursor-of:"+first.ID, nil)
	if f := readFrame(t, r); f.id != "evt_002" {
		t.Errorf("first frame after cursor = %q, want evt_002", f.id)
	}
}

// TestWorkspaceStreamReplaysThenFollows: the workspace stream delivers every
// event in the org in occurrence order, then follows live appends — the same
// machinery as the mandate stream, resumed on (occurred_at, id) instead of
// sequence.
func TestWorkspaceStreamReplaysThenFollows(t *testing.T) {
	h := newStreamHarness(t)
	h.events.append(1)
	h.events.append(2)

	resp, r := h.open(t, "/v1/events/stream", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if f := readFrame(t, r); f.id != "evt_001" {
		t.Errorf("first frame = %q, want evt_001", f.id)
	}
	if f := readFrame(t, r); f.id != "evt_002" {
		t.Errorf("second frame = %q, want evt_002", f.id)
	}

	live := h.events.append(3)
	if f := readFrame(t, r); f.id != live.ID {
		t.Errorf("live frame id = %q, want %q", f.id, live.ID)
	}
}

// TestWorkspaceStreamResumes proves both workspace resume inputs restart strictly
// after the named position: the Last-Event-ID header and the `after` cursor.
func TestWorkspaceStreamResumes(t *testing.T) {
	t.Run("Last-Event-ID", func(t *testing.T) {
		h := newStreamHarness(t)
		first := h.events.append(1)
		h.events.append(2)
		_, r := h.open(t, "/v1/events/stream", map[string]string{"Last-Event-ID": first.ID})
		if f := readFrame(t, r); f.id != "evt_002" {
			t.Errorf("first frame after resume = %q, want evt_002", f.id)
		}
	})
	t.Run("after cursor", func(t *testing.T) {
		h := newStreamHarness(t)
		first := h.events.append(1)
		h.events.append(2)
		_, r := h.open(t, "/v1/events/stream?after=cursor-of:"+first.ID, nil)
		if f := readFrame(t, r); f.id != "evt_002" {
			t.Errorf("first frame after cursor = %q, want evt_002", f.id)
		}
	})
}

// TestWorkspaceStreamRejectsBadResumePoints: an unknown Last-Event-ID or an
// undecodable cursor is a 400 before the stream opens, never a silent restart.
func TestWorkspaceStreamRejectsBadResumePoints(t *testing.T) {
	h := newStreamHarness(t)
	h.events.append(1)

	cases := []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{name: "unknown Last-Event-ID", path: "/v1/events/stream",
			headers: map[string]string{"Last-Event-ID": "evt_unknown"}},
		{name: "invalid after cursor", path: "/v1/events/stream?after=garbage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := h.open(t, tc.path, tc.headers)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

// TestStreamRejectsBadResumePoints: a resume point that names nothing in this
// mandate is a caller error before any stream opens, never a silent restart
// from zero (which would replay history the client says it already has).
func TestStreamRejectsBadResumePoints(t *testing.T) {
	h := newStreamHarness(t)
	h.events.append(1)

	cases := []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{name: "unknown Last-Event-ID", path: streamPath(),
			headers: map[string]string{"Last-Event-ID": "evt_unknown"}},
		{name: "invalid after cursor", path: streamPath() + "?after=garbage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := h.open(t, tc.path, tc.headers)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			var env struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if env.Error.Code != "invalid_parameter" {
				t.Errorf("code = %q, want invalid_parameter", env.Error.Code)
			}
		})
	}
}

func TestStreamUnknownMandateIsNotFound(t *testing.T) {
	h := newStreamHarness(t)
	resp, _ := h.open(t, "/v1/mandates/mnd_unknown/events/stream", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// TestStreamHeartbeatsWhenQuiet proves a quiet stream still emits comment
// traffic, so proxies and clients keep the connection alive.
func TestStreamHeartbeatsWhenQuiet(t *testing.T) {
	h := newStreamHarness(t)
	_, r := h.open(t, streamPath(), nil)
	f := readFrame(t, r)
	if f.comment == "" {
		t.Errorf("first quiet frame = %+v, want a heartbeat comment", f)
	}
}

// TestShutdownEndsOpenStreams proves graceful drain: Shutdown closes every
// open stream promptly rather than leaving them to hold the HTTP server's
// Shutdown until its deadline.
func TestShutdownEndsOpenStreams(t *testing.T) {
	h := newStreamHarness(t)
	h.events.append(1)
	_, r := h.open(t, streamPath(), nil)
	readFrame(t, r) // the stream is live

	h.handler.Shutdown()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stream should end cleanly, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not end after Shutdown")
	}
}
