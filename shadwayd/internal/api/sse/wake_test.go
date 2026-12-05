package sse

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

// newWakeHarness mounts the handler with a real hub fed by a test channel and a
// backstop long enough that only a wake can deliver within the test.
func newWakeHarness(t testing.TB, heartbeat time.Duration) (*streamHarness, chan storage.Notification, *wakehub.Hub) {
	t.Helper()
	notes := make(chan storage.Notification)
	hub := wakehub.New(notes, wakehub.DefaultRoutes())
	t.Cleanup(hub.Close)
	events := &fakeEvents{}
	handler := New(Deps{
		Mandates: fakeMandates{}, Events: events, Waker: hub,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:   time.Hour, Heartbeat: heartbeat,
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
	t.Cleanup(server.Close)
	t.Cleanup(handler.Shutdown)
	return &streamHarness{handler: handler, events: events, server: server}, notes, hub
}

// waitSubscribed blocks until n streams hold a subscription, so a test's
// notification cannot race the stream's subscribe.
func waitSubscribed(t testing.TB, hub *wakehub.Hub, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for hub.Subscribers() < n {
		if time.Now().After(deadline) {
			t.Fatalf("subscribers = %d, want %d", hub.Subscribers(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// readFrameWithin reads one frame or fails if none arrives within d.
func readFrameWithin(t *testing.T, h *streamHarness, open func() frame, d time.Duration) frame {
	t.Helper()
	got := make(chan frame, 1)
	go func() { got <- open() }()
	select {
	case f := <-got:
		return f
	case <-time.After(d):
		t.Fatalf("no frame within %v", d)
		return frame{}
	}
}

// TestWakeDeliversWithoutPolling proves an appended event reaches both the
// mandate and the workspace stream as soon as its notification arrives, with
// the backstop far in the future, and that a notification for another mandate
// wakes neither into a spurious frame.
func TestWakeDeliversWithoutPolling(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "mandate stream", path: streamPath()},
		{name: "workspace stream", path: "/v1/events/stream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, notes, hub := newWakeHarness(t, time.Hour)
			_, r := h.open(t, tc.path, nil)
			waitSubscribed(t, hub, 1)

			// Another mandate's event wakes nothing this stream shows.
			notes <- storage.Notification{Channel: storage.ChannelEventAppended, Payload: testOrg + "|test|mnd_other"}

			e := h.events.append(1)
			notes <- storage.Notification{Channel: storage.ChannelEventAppended, Payload: testOrg + "|test|" + testMandate}
			f := readFrameWithin(t, h, func() frame { return readFrame(t, r) }, 2*time.Second)
			if f.id != e.ID {
				t.Fatalf("frame = %+v, want %s", f, e.ID)
			}
		})
	}
}

// TestLostWakeWaitsForBackstop proves the notification, not a hidden poll, is
// what delivers: an event appended without one stays unsent until the listener
// resubscribes, which wakes every stream in case something was missed.
func TestLostWakeWaitsForBackstop(t *testing.T) {
	h, notes, hub := newWakeHarness(t, time.Hour)
	_, r := h.open(t, streamPath(), nil)
	waitSubscribed(t, hub, 1)

	e := h.events.append(1)
	got := make(chan frame, 1)
	go func() { got <- readFrame(t, r) }()
	select {
	case f := <-got:
		t.Fatalf("frame %+v delivered without a wake", f)
	case <-time.After(100 * time.Millisecond):
	}
	notes <- storage.Notification{Channel: storage.ListenerResubscribed}
	select {
	case f := <-got:
		if f.id != e.ID {
			t.Fatalf("frame = %+v, want %s", f, e.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resubscribe did not wake the stream")
	}
}

// TestWakeStreamStillHeartbeats proves a quiet stream keeps its keep-alive
// cadence even though it no longer polls every second.
func TestWakeStreamStillHeartbeats(t *testing.T) {
	h, _, _ := newWakeHarness(t, 30*time.Millisecond)
	_, r := h.open(t, streamPath(), nil)
	f := readFrameWithin(t, h, func() frame { return readFrame(t, r) }, 2*time.Second)
	if f.comment == "" {
		t.Fatalf("first quiet frame = %+v, want a heartbeat comment", f)
	}
}

// TestClosedStreamUnsubscribes proves a stream that ends releases its hub
// subscription, so fan-out cost tracks open streams only.
func TestClosedStreamUnsubscribes(t *testing.T) {
	h, _, hub := newWakeHarness(t, time.Hour)
	resp, _ := h.open(t, streamPath(), nil)
	waitSubscribed(t, hub, 1)
	_ = resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for hub.Subscribers() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("subscribers = %d after close, want 0", hub.Subscribers())
		}
		time.Sleep(time.Millisecond)
	}
}
