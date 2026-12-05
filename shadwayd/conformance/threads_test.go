package conformance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Threads are chat with Shadway: the POSTs that send a message stream the
// reply as Server-Sent Events, so they are proven here frame by frame; every
// one-response thread operation is validated against the contract like any
// other route.

// threadFrame is one decoded frame of a thread stream.
type threadFrame struct {
	ID   string
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// readThreadFrames reads frames until one of the given type arrives.
func readThreadFrames(t *testing.T, r *bufio.Reader, until string) []threadFrame {
	t.Helper()
	var frames []threadFrame
	var id, data string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended before a %s event (got %d frames): %v", until, len(frames), err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "" && data != "":
			var f threadFrame
			if err := json.Unmarshal([]byte(data), &f); err != nil {
				t.Fatalf("frame data is not a ThreadEvent: %v (%q)", err, data)
			}
			if id == "" || f.Type == "" || len(f.Data) == 0 {
				t.Fatalf("frame %q lacks an id, type, or data", data)
			}
			f.ID = id
			frames = append(frames, f)
			if f.Type == until {
				return frames
			}
			id, data = "", ""
		}
	}
}

// postStream sends a streamed thread request and returns its reader.
func (h *harness) postStream(t *testing.T, path string, body any) (*http.Response, *bufio.Reader) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.server.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.testSecret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

// startReply is a model reply that starts the job the message asks for.
func startReply(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	turn, _ := json.Marshal(map[string]any{
		"action": "start", "reply": "I'll email Acme's billing contact and get a payment date.",
		"job": map[string]any{
			"title": "Chase the invoice", "objective": "Collect the overdue invoice from Acme.",
			"steps": []string{"Email Acme's billing contact"}, "capabilities": []string{"email.send"},
			"guidance": []string{"Stay polite."}, "doneWhen": "Acme confirms a payment date.",
		},
	})
	return modeldriver.Completion{
		Text: "I'll email Acme's billing contact and get a payment date.", StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{{Name: "respond", Input: turn}},
	}, nil
}

func TestThreadLifecycleConforms(t *testing.T) {
	h := newHarness(t)
	h.seedGrantableAgent(t)
	if err := h.store.SetCapabilityExecutionMode(context.Background(), h.orgID, "test", "email.send", "available"); err != nil {
		t.Fatal(err)
	}
	h.chat.set(startReply)

	resp, stream := h.postStream(t, "/v1/threads", map[string]any{
		"message": "Get Acme to pay the overdue invoice.", "client_message_id": "client-msg-0001",
	})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") ||
		resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("create: status %d, headers %v", resp.StatusCode, resp.Header)
	}
	frames := readThreadFrames(t, stream, "done")
	if frames[0].Type != "thread" {
		t.Fatalf("first event = %s, want the thread snapshot", frames[0].Type)
	}
	var done struct {
		ReplyID string `json:"reply_id"`
		Thread  struct {
			Id       string   `json:"id"`
			State    string   `json:"state"`
			Revision int      `json:"revision"`
			Mandate  string   `json:"mandate"`
			Mandates []string `json:"mandates"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(frames[len(frames)-1].Data, &done); err != nil {
		t.Fatal(err)
	}
	// The message itself starts the job: there is no draft or Start step.
	if done.ReplyID == "" || done.Thread.State != "live" || done.Thread.Mandate == "" || len(done.Thread.Mandates) != 1 {
		t.Fatalf("done = %+v, want a live thread on one job", done)
	}
	threadID := done.Thread.Id

	resp, body := h.call(http.MethodGet, "/v1/threads/"+threadID, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get: status %d (%s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodGet, "/v1/threads?limit=10", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), threadID) {
		t.Fatalf("list: status %d (%s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	// Another person (here, the live-mode key's actor) cannot see the thread.
	resp, body = h.call(http.MethodGet, "/v1/threads/"+threadID, h.liveSecret, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign read: status %d (%s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodPost, "/v1/threads/"+threadID+"/messages", h.testSecret, map[string]any{
		"message": "Actually, wait.", "client_message_id": "client-msg-0002", "expected_revision": done.Thread.Revision - 1,
	}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale send: status %d (%s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)

	resp, body = h.call(http.MethodGet, "/v1/mandates/"+done.Thread.Mandate, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), threadID) {
		t.Fatalf("launched mandate: status %d (%s)", resp.StatusCode, body)
	}

	// The thread stream opens with a snapshot of the saved thread.
	resp, reader := h.openStream(t, "/v1/threads/"+threadID+"/stream", h.testSecret, nil)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(reader)
		t.Fatalf("stream: status %d (%s)", resp.StatusCode, raw)
	}
	snapshot := readThreadFrames(t, reader, "thread")
	if !strings.Contains(string(snapshot[0].Data), `"state":"live"`) {
		t.Fatalf("stream snapshot = %s", snapshot[0].Data)
	}
}

func TestThreadRequestsAreValidated(t *testing.T) {
	h := newHarness(t)
	for _, tc := range []struct {
		name string
		body any
	}{
		{name: "missing client id", body: map[string]any{"message": "Hi"}},
		{name: "short client id", body: map[string]any{"message": "Hi", "client_message_id": "abc"}},
		{name: "unknown field", body: map[string]any{"message": "Hi", "client_message_id": "client-msg-0001", "agent": "x"}},
		{name: "blank message", body: map[string]any{"message": "  ", "client_message_id": "client-msg-0001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := h.call(http.MethodPost, "/v1/threads", h.testSecret, tc.body, nil)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status %d (%s), want 400", resp.StatusCode, body)
			}
			h.assertConforms(resp, body)
		})
	}
	resp, body := h.call(http.MethodPost, "/v1/threads", "", map[string]any{"message": "Hi", "client_message_id": "client-msg-0001"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: status %d (%s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
}
