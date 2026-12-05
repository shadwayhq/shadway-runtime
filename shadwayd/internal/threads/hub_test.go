package threads

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
)

func TestHubResumesOnlyItsOwnRecentEvents(t *testing.T) {
	h := newHub("boot_a", time.Now)
	h.begin("thr_1", "msg_1")
	first := h.publish("thr_1", Event{Type: eventText, replyID: "msg_1", Data: textDelta{ReplyID: "msg_1", Delta: "Hel"}})
	h.publish("thr_1", Event{Type: eventText, replyID: "msg_1", Data: textDelta{ReplyID: "msg_1", Delta: "lo"}})

	sub, _, replay, resumed, _ := h.subscribe("thr_1", first.ID)
	sub.Close()
	if !resumed || len(replay) != 1 || replay[0].Data.(textDelta).Delta != "lo" {
		t.Fatalf("resume after %s: resumed %v, replay %+v", first.ID, resumed, replay)
	}
	// An id from another process, or one this process never issued, cannot
	// resume: the reader gets a fresh snapshot and the reply's text so far.
	for _, id := range []string{"boot_b.1", "boot_a.99", "garbage", ""} {
		sub, _, _, resumed, catchUp := h.subscribe("thr_1", id)
		sub.Close()
		if resumed || len(catchUp) != 1 || catchUp[0].Data.(textDelta).Delta != "Hello" {
			t.Fatalf("resume from %q: resumed %v, catch-up %+v", id, resumed, catchUp)
		}
	}
	h.finish("thr_1", "msg_1", Event{Type: eventDone, replyID: "msg_1"})
	if h.running("thr_1", "msg_1") {
		t.Fatal("finished reply still running")
	}
}

func TestHubCutsOffASubscriberThatFallsBehind(t *testing.T) {
	h := newHub("boot_a", time.Now)
	slow, _, _, _, _ := h.subscribe("thr_1", "")
	for range subscriberBuffer + 1 {
		h.publish("thr_1", Event{Type: eventMessage})
	}
	n := 0
	for range slow.Events() {
		n++
	}
	if n != subscriberBuffer {
		t.Fatalf("delivered %d events before closing, want %d", n, subscriberBuffer)
	}
	// Its history still lets it resume where it stopped.
	sub, _, replay, resumed, _ := h.subscribe("thr_1", "boot_a."+strconv.Itoa(subscriberBuffer))
	sub.Close()
	if !resumed || len(replay) != 1 {
		t.Fatalf("resume after the cut: resumed %v, %d events", resumed, len(replay))
	}
}

// TestStreamSnapshotsChangesFromAnotherProcess proves a stream shows a change
// only the database knows about, both when it learns of it by polling and when
// the version NOTIFY wakes it. The notified case polls hourly, so only the
// notification can deliver within the test.
func TestStreamSnapshotsChangesFromAnotherProcess(t *testing.T) {
	cases := []struct {
		name   string
		notify bool
	}{
		{name: "polling"},
		{name: "notified", notify: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(*Deps)
			if tc.notify {
				mutate = append(mutate, func(d *Deps) {
					listener, err := d.Store.Listen(context.Background(), d.Logger, storage.ChannelThreadChanged)
					if err != nil {
						t.Fatal(err)
					}
					hub := wakehub.New(listener.Notifications(), wakehub.DefaultRoutes())
					t.Cleanup(func() { listener.Close(); hub.Close() })
					d.Waker = hub
					d.Limits.StreamPoll = time.Hour
				})
			}
			streamSnapshotsChangeFromAnotherProcess(t, newFixture(t, textReply("Hello."), mutate...))
		})
	}
}

func streamSnapshotsChangeFromAnotherProcess(t *testing.T, f *fixture) {
	t.Helper()
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hi", ClientMessageID: "client-msg-1"})
	if err != nil {
		t.Fatal(err)
	}
	collect(t, reply)

	handlers := f.svc.Handlers(nil)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/threads/{thread_id}/stream", func(w http.ResponseWriter, r *http.Request) {
		handlers.Stream(w, r.WithContext(reqctx.WithPrincipal(r.Context(), f.p)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer f.svc.CloseStreams()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/threads/"+reply.Thread.Id+"/stream", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	frames := bufio.NewReader(resp.Body)
	if first := nextFrame(t, frames); first.Type != eventThread {
		t.Fatalf("first frame = %s, want the snapshot", first.Type)
	}

	// Another process adds an update; only the database knows.
	if _, err := f.pool.Exec(f.ctx, `insert into thread_messages (thread_id, seq, id, role, kind, body) values ($1, 3, 'msg_elsewhere', 'assistant', 'update', 'From elsewhere.')`, reply.Thread.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `update threads set version = version + 1 where id = $1`, reply.Thread.Id); err != nil {
		t.Fatal(err)
	}
	next := nextFrame(t, frames)
	if next.Type != eventThread || !strings.Contains(string(next.Data), "From elsewhere.") {
		t.Fatalf("frame after the change = %s %s", next.Type, next.Data)
	}
}

type frame struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func nextFrame(t *testing.T, r *bufio.Reader) frame {
	t.Helper()
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		if data, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "data: "); ok {
			var f frame
			if err := json.Unmarshal([]byte(data), &f); err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
}
