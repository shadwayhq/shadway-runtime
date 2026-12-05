package threads

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// TestRelayPayloads proves the sender merges a reply's consecutive text into
// one event, keeps every event in order, and keeps each notification under the
// size limit, cutting an oversized event down to its end marker.
func TestRelayPayloads(t *testing.T) {
	s := &Service{boot: "boot_a", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	big := strings.Repeat("x", maxRelayPayload)
	items := []relayItem{
		{threadID: "thr_1", event: Event{Type: eventStatus, replyID: "r1", Data: replyStatus{ReplyID: "r1", Status: "configuring"}}},
		{threadID: "thr_1", event: Event{Type: eventText, replyID: "r1", Data: textDelta{ReplyID: "r1", Delta: "Hel"}}},
		{threadID: "thr_1", event: Event{Type: eventText, replyID: "r1", Data: textDelta{ReplyID: "r1", Delta: "lo"}}},
		{threadID: "thr_2", event: Event{Type: eventText, replyID: "r2", Data: textDelta{ReplyID: "r2", Delta: "Other"}}},
		{threadID: "thr_1", event: Event{Type: eventDone, replyID: "r1", version: 7, Data: map[string]string{"thread": big}}},
	}
	var got []relayMessage
	for _, p := range s.relayPayloads(items) {
		if len(p) > 8000 {
			t.Fatalf("payload of %d bytes exceeds the NOTIFY limit", len(p))
		}
		var b relayBatch
		if err := json.Unmarshal([]byte(p), &b); err != nil {
			t.Fatal(err)
		}
		if b.Boot != "boot_a" {
			t.Fatalf("boot = %q", b.Boot)
		}
		got = append(got, b.Events...)
	}
	want := []struct {
		thread, typ, text string
		hasData           bool
	}{
		{"thr_1", eventStatus, "", true},
		{"thr_1", eventText, "Hello", true},
		{"thr_2", eventText, "Other", true},
		{"thr_1", eventDone, "", false},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d events %+v, want %d", len(got), got, len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Thread != w.thread || g.Type != w.typ || (g.Data != nil) != w.hasData {
			t.Fatalf("event %d = %+v, want %+v", i, g, w)
		}
		if w.text != "" {
			var d textDelta
			if err := json.Unmarshal(g.Data, &d); err != nil || d.Delta != w.text {
				t.Fatalf("event %d text = %q, want %q", i, d.Delta, w.text)
			}
		}
	}
	if got[3].Version != 7 {
		t.Fatalf("done version = %d, want 7", got[3].Version)
	}
}

// TestReceiveRelay proves another process's events land in the hub with
// catch-up for a late reader, and this process's own echo is ignored.
func TestReceiveRelay(t *testing.T) {
	s := &Service{boot: "boot_b", hub: newHub("boot_b", time.Now)}
	send := func(boot string, msgs ...relayMessage) {
		b, _ := json.Marshal(relayBatch{Boot: boot, Events: msgs})
		s.receiveRelay(string(b))
	}
	text := func(d string) relayMessage {
		data, _ := json.Marshal(textDelta{ReplyID: "r1", Delta: d})
		return relayMessage{Thread: "thr_1", Type: eventText, Reply: "r1", Data: data}
	}
	send("boot_b", text("ignored"))
	send("boot_a", text("Hel"), text("lo"))

	sub, _, _, _, catchUp := s.hub.subscribe("thr_1", "")
	defer sub.Close()
	if len(catchUp) != 1 || catchUp[0].Data.(textDelta).Delta != "Hello" {
		t.Fatalf("catch-up = %+v, want the relayed text only", catchUp)
	}
	if s.hub.running("thr_1", "r1") {
		t.Fatal("a relayed reply must not count as running here")
	}
	send("boot_a", relayMessage{Thread: "thr_1", Type: eventDone, Reply: "r1"})
	sub2, _, _, _, catchUp := s.hub.subscribe("thr_1", "")
	defer sub2.Close()
	if len(catchUp) != 0 {
		t.Fatalf("catch-up after the reply ended = %+v, want none", catchUp)
	}
}

// testRelay is the composition root's relay, rebuilt here: NOTIFY out, the
// process's hub in.
type testRelay struct {
	store *storage.Store
	hub   *wakehub.Hub
}

func (r testRelay) Send(ctx context.Context, payload string) error {
	return r.store.Notify(ctx, storage.ChannelThreadEvent, payload)
}

func (r testRelay) Subscribe(fn func(string)) func() {
	return r.hub.Handle(storage.ChannelThreadEvent, fn)
}

// process gives a service its own database pool, listener and hub, the way a
// separate API process has them.
func process(t *testing.T, store *storage.Store) (Relay, *wakehub.Hub) {
	t.Helper()
	l, err := store.Listen(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		storage.ChannelThreadChanged, storage.ChannelThreadEvent)
	if err != nil {
		t.Fatal(err)
	}
	hub := wakehub.New(l.Notifications(), wakehub.DefaultRoutes())
	t.Cleanup(func() { hub.Close(); l.Close() })
	return testRelay{store: store, hub: hub}, hub
}

// TestReplyStreamsToAnotherProcess runs a reply in one API process and watches
// its thread from a second one that shares only the database: the second
// process's stream gets the text written so far as catch-up, then the rest of
// the reply live, then its end.
func TestReplyStreamsToAnotherProcess(t *testing.T) {
	gate := make(chan struct{})
	plan := planFunc(func(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		if req.OnToolArguments == nil {
			// Narration: plain text, no tool.
			return modeldriver.Completion{Text: "ok", StopReason: modeldriver.StopEndTurn}, nil
		}
		if err := streamReply(req, "Hel"); err != nil {
			return modeldriver.Completion{}, err
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return modeldriver.Completion{}, ctx.Err()
		}
		if err := streamReply(req, "Hel", "lo."); err != nil {
			return modeldriver.Completion{}, err
		}
		return turnCompletion(Turn{Action: actionReply, Reply: "Hello."}), nil
	})
	f := newFixture(t, plan, func(d *Deps) {
		d.Relay, d.Waker = process(t, d.Store)
		d.Limits.StreamPoll = time.Hour
	})
	f.svc.Start()

	// The second process: same database, its own pool, listener and hub.
	storeB, err := storage.New(context.Background(), os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(storeB.Close)
	depsB := f.svc.deps
	depsB.Store = storeB
	depsB.Relay, depsB.Waker = process(t, storeB)
	depsB.Limits = Limits{StreamPoll: time.Hour, Heartbeat: time.Second}
	b, err := New(depsB)
	if err != nil {
		t.Fatal(err)
	}
	b.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b.Stop(ctx)
	})

	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Hi", ClientMessageID: "client-relay-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Close()
	threadID := reply.Thread.Id

	// Wait until the first text has crossed to the second process.
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.hub.mu.Lock()
		th, ok := b.hub.threads[threadID]
		crossed := ok && th.remote != nil && th.remote.text.String() == "Hel"
		b.hub.mu.Unlock()
		if crossed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reply's text never reached the second process")
		}
		time.Sleep(10 * time.Millisecond)
	}

	mux := http.NewServeMux()
	handlers := b.Handlers(nil)
	mux.HandleFunc("GET /v1/threads/{thread_id}/stream", func(w http.ResponseWriter, r *http.Request) {
		handlers.Stream(w, r.WithContext(reqctx.WithPrincipal(r.Context(), f.p)))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	defer b.CloseStreams()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/v1/threads/"+threadID+"/stream", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	frames := bufio.NewReader(resp.Body)

	if first := nextFrame(t, frames); first.Type != eventThread {
		t.Fatalf("first frame = %s, want the snapshot", first.Type)
	}
	if catchUp := nextFrame(t, frames); catchUp.Type != eventText || !strings.Contains(string(catchUp.Data), `"Hel"`) {
		t.Fatalf("catch-up frame = %s %s, want the text so far", catchUp.Type, catchUp.Data)
	}
	close(gate)
	sawLive, sawEnd := false, false
	for !sawEnd {
		fr := nextFrame(t, frames)
		switch {
		case fr.Type == eventText && strings.Contains(string(fr.Data), `"lo."`):
			sawLive = true
		case fr.Type == eventDone,
			fr.Type == eventThread && strings.Contains(string(fr.Data), "Hello."):
			sawEnd = true
		}
	}
	if !sawLive {
		t.Fatal("the rest of the reply did not stream live to the second process")
	}
	collect(t, reply)
}
