package sse

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

// fakeVisits is a BrowserRunSource whose run a test changes in place.
type fakeVisits struct {
	mu      sync.Mutex
	version int
	visit   service.BrowserVisit
	reads   int
}

func (f *fakeVisits) set(fn func(*service.BrowserVisit)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.visit)
	f.version++
}

func (f *fakeVisits) Version(_ context.Context, orgID, mode, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.visit.Run.ID || orgID != testOrg {
		return "", storage.ErrNotFound
	}
	return string(rune('a' + f.version)), nil
}

func (f *fakeVisits) Visit(_ context.Context, _, _, _ string, _ *service.LiveCache) (service.BrowserVisit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.visit, nil
}

// visitView is the test render: just what the assertions read.
type visitView struct {
	Status  string `json:"status"`
	LiveURL string `json:"live_url"`
	Session int    `json:"session"`
	Steps   int    `json:"steps"`
}

func renderVisit(v service.BrowserVisit) any {
	out := visitView{Status: v.Run.Status, Session: v.LiveSession, Steps: len(v.Steps)}
	if v.Live != nil {
		out.LiveURL = v.Live.URL
	}
	return out
}

func newVisitHarness(t *testing.T, src *fakeVisits) (*httptest.Server, chan storage.Notification, *wakehub.Hub) {
	t.Helper()
	notes := make(chan storage.Notification)
	hub := wakehub.New(notes, wakehub.DefaultRoutes())
	t.Cleanup(hub.Close)
	handler := New(Deps{
		Mandates: fakeMandates{}, Events: &fakeEvents{}, Waker: hub,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Poll:   time.Hour, Heartbeat: time.Hour,
	})
	mux := http.NewServeMux()
	mux.Handle("GET /v1/browser_runs/{browser_run}/stream", func() http.HandlerFunc {
		next := handler.ServeBrowserRun(src, renderVisit)
		return func(w http.ResponseWriter, r *http.Request) {
			p := reqctx.Principal{OrgID: testOrg, Mode: "test"}
			next(w, r.WithContext(reqctx.WithPrincipal(r.Context(), p)))
		}
	}())
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(handler.Shutdown)
	return server, notes, hub
}

func decodeVisit(t *testing.T, f frame) visitView {
	t.Helper()
	if f.event != "browser_visit" {
		t.Fatalf("event = %q, want browser_visit", f.event)
	}
	var v visitView
	if err := json.Unmarshal([]byte(f.data), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestBrowserRunStreamFollowsASessionSwap proves the stream sends the visit
// first, then a fresh snapshot carrying the new session's view as soon as the
// run moves to it: the viewer never has to poll to find out.
func TestBrowserRunStreamFollowsASessionSwap(t *testing.T) {
	src := &fakeVisits{visit: service.BrowserVisit{
		Run:         storage.BrowserRun{ID: "brn_1", Status: storage.BrowserRunRunning, SessionCount: 1},
		Live:        &browser.LiveView{URL: "https://live.test/one"},
		LiveSession: 1,
	}}
	server, notes, hub := newVisitHarness(t, src)
	h := &streamHarness{server: server}
	resp, r := h.open(t, "/v1/browser_runs/brn_1/stream", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	first := decodeVisit(t, readFrameWithin(t, h, func() frame { return readFrame(t, r) }, time.Second))
	if first.LiveURL != "https://live.test/one" || first.Session != 1 {
		t.Fatalf("first = %+v", first)
	}
	waitSubscribed(t, hub, 1)

	src.set(func(v *service.BrowserVisit) {
		v.Run.SessionCount, v.LiveSession = 2, 2
		v.Live = &browser.LiveView{URL: "https://live.test/two"}
	})
	notes <- storage.Notification{Channel: storage.ChannelBrowserRunChanged, Payload: testOrg + "|test|brn_1"}
	next := decodeVisit(t, readFrameWithin(t, h, func() frame { return readFrame(t, r) }, time.Second))
	if next.LiveURL != "https://live.test/two" || next.Session != 2 {
		t.Fatalf("after swap = %+v, want the second session's view", next)
	}
}

// TestBrowserRunStreamEndsAfterTheRunSettles proves a finished run's stream
// closes once its settle grace has passed.
func TestBrowserRunStreamEndsAfterTheRunSettles(t *testing.T) {
	long := time.Now().Add(-time.Hour)
	src := &fakeVisits{visit: service.BrowserVisit{
		Run: storage.BrowserRun{ID: "brn_2", Status: storage.BrowserRunCompleted, FinishedAt: &long},
	}}
	server, _, _ := newVisitHarness(t, src)
	h := &streamHarness{server: server}
	_, r := h.open(t, "/v1/browser_runs/brn_2/stream", nil)
	if v := decodeVisit(t, readFrame(t, r)); v.Status != storage.BrowserRunCompleted {
		t.Fatalf("visit = %+v", v)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.ReadString('\n')
		done <- err
	}()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Fatalf("read after settle = %v, want EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream stayed open after the run settled")
	}
}

// TestBrowserRunStreamUnknownRunIsNotFound proves another tenant's run, or a
// missing one, is a 404 before any stream opens.
func TestBrowserRunStreamUnknownRunIsNotFound(t *testing.T) {
	src := &fakeVisits{visit: service.BrowserVisit{Run: storage.BrowserRun{ID: "brn_3"}}}
	server, _, _ := newVisitHarness(t, src)
	h := &streamHarness{server: server}
	resp, _ := h.open(t, "/v1/browser_runs/brn_nope/stream", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}
