package conformance

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The event stream is the one hand-written operation (see the gen package's
// exclusion note), so its conformance is proven here end to end over a real
// mandate: history replay, live follow across a state change, Last-Event-ID
// resume, and the same auth and error envelope discipline as every generated
// route. The REST list it pairs with for gap recovery is proven ascending.

// openStream starts a raw streaming GET — the harness's buffered call helper
// cannot read a response that never ends.
func (h *harness) openStream(t *testing.T, path, secret string, headers map[string]string) (*http.Response, *bufio.Reader) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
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

// streamEvent is the decoded `data` payload of one non-comment frame.
type streamEvent struct {
	Id       string `json:"id"`
	Object   string `json:"object"`
	Type     string `json:"type"`
	Mandate  string `json:"mandate"`
	Sequence int64  `json:"sequence"`
}

// readStreamEvent reads frames until one carries an event, skipping heartbeat
// comments, and fails the test if none arrives within the deadline baked into
// the reader's request context.
func readStreamEvent(t *testing.T, r *bufio.Reader) (id string, ev streamEvent) {
	t.Helper()
	var data string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended while waiting for an event: %v", err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "" && data != "":
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatalf("frame data is not an Event: %v (%q)", err, data)
			}
			return id, ev
		}
	}
}

func TestMandateEventsListAscendsForGapRecovery(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)
	// A lifecycle command appends a second event behind the creation event.
	resp, body := h.call(http.MethodPost, "/v1/mandates/"+mandateID+"/cancel", h.testSecret,
		map[string]any{"reason": "listing test"}, map[string]string{"Idempotency-Key": "cancel-" + mandateID})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d (body: %s)", resp.StatusCode, body)
	}

	resp, body = h.call(http.MethodGet, "/v1/mandates/"+mandateID+"/events?limit=1", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	var page struct {
		Data []struct {
			Type     string `json:"type"`
			Sequence int64  `json:"sequence"`
		} `json:"data"`
		HasMore    bool    `json:"has_more"`
		NextCursor *string `json:"next_cursor"`
	}
	h.decode(body, &page)
	if len(page.Data) != 1 || page.Data[0].Sequence != 1 || page.Data[0].Type != "mandate.created" {
		t.Fatalf("first page = %+v, want sequence 1 mandate.created", page)
	}
	if !page.HasMore || page.NextCursor == nil {
		t.Fatalf("first page = %+v, want a next cursor", page)
	}

	resp, body = h.call(http.MethodGet,
		"/v1/mandates/"+mandateID+"/events?limit=1&after="+*page.NextCursor, h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second page status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	h.decode(body, &page)
	if len(page.Data) != 1 || page.Data[0].Sequence != 2 {
		t.Fatalf("second page = %+v, want sequence 2", page)
	}

	// A cursor fabricated by the caller is rejected, not silently restarted.
	resp, body = h.call(http.MethodGet,
		"/v1/mandates/"+mandateID+"/events?after=bogus", h.testSecret, nil, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bogus cursor status = %d (body: %s)", resp.StatusCode, body)
	}
	h.assertConforms(resp, body)
	assertErrorCode(t, body, "invalid_parameter")
}

func TestMandateEventStreamDeliversAndResumes(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)
	streamPath := "/v1/mandates/" + mandateID + "/events/stream"

	resp, r := h.openStream(t, streamPath, h.testSecret, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if resp.Header.Get("Shadway-Request-Id") == "" {
		t.Error("stream response is missing Shadway-Request-Id")
	}

	// History replays first: the creation event, as the same Event JSON the
	// REST reads return.
	frameID, ev := readStreamEvent(t, r)
	if ev.Type != "mandate.created" || ev.Sequence != 1 || ev.Object != "event" || ev.Mandate != mandateID {
		t.Fatalf("first frame = %+v, want mandate.created sequence 1", ev)
	}
	if frameID != ev.Id {
		t.Errorf("sse id %q != event id %q", frameID, ev.Id)
	}

	// A state change made while the stream is open arrives on it.
	cmdResp, cmdBody := h.call(http.MethodPost, "/v1/mandates/"+mandateID+"/cancel", h.testSecret,
		map[string]any{"reason": "stream test"}, map[string]string{"Idempotency-Key": "cancel-" + mandateID})
	if cmdResp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d (body: %s)", cmdResp.StatusCode, cmdBody)
	}
	_, live := readStreamEvent(t, r)
	if live.Type != "mandate.status_changed" || live.Sequence != 2 {
		t.Fatalf("live frame = %+v, want mandate.status_changed sequence 2", live)
	}

	// Reconnecting with Last-Event-ID resumes strictly after it: nothing is
	// replayed, and the next thing on a quiet stream is heartbeat traffic.
	_, resumed := h.openStream(t, streamPath, h.testSecret, map[string]string{"Last-Event-ID": live.Id})
	line, err := resumed.ReadString('\n')
	if err != nil {
		t.Fatalf("resumed stream ended: %v", err)
	}
	if !strings.HasPrefix(line, ":") {
		t.Errorf("resumed stream sent %q, want only a heartbeat comment (no replay)", line)
	}
}

func TestMandateEventStreamErrorPaths(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)
	streamPath := "/v1/mandates/" + mandateID + "/events/stream"

	t.Run("unauthenticated", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, streamPath, "", nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
	})

	t.Run("unknown mandate", func(t *testing.T) {
		resp, body := h.call(http.MethodGet,
			"/v1/mandates/mnd_00000000000000000000000000/events/stream", h.testSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		h.assertConforms(resp, body)
		assertErrorCode(t, body, "resource_missing")
	})

	t.Run("cross-mode mandate is invisible", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, streamPath, h.liveSecret, nil, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body: %s)", resp.StatusCode, body)
		}
		assertErrorCode(t, body, "resource_missing")
	})

	t.Run("foreign Last-Event-ID is rejected", func(t *testing.T) {
		resp, body := h.call(http.MethodGet, streamPath, h.testSecret, nil,
			map[string]string{"Last-Event-ID": "evt_00000000000000000000000000"})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, body)
		}
		assertErrorCode(t, body, "invalid_parameter")
	})
}

// TestMandateEventStreamSurvivesQuiet proves heartbeats flow on an idle
// stream within the configured interval, keeping intermediaries from timing
// the connection out.
func TestMandateEventStreamSurvivesQuiet(t *testing.T) {
	h := newHarness(t)
	mandateID, _ := h.seedSemanticMandate(t)

	_, r := h.openStream(t, "/v1/mandates/"+mandateID+"/events/stream", h.testSecret, nil)
	// Drain the creation event, then expect a comment within a few heartbeat
	// intervals (harness pacing: 250ms).
	readStreamEvent(t, r)
	deadline := time.After(3 * time.Second)
	got := make(chan string, 1)
	go func() {
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, ":") {
				got <- line
				return
			}
		}
	}()
	select {
	case <-got:
	case <-deadline:
		t.Fatal("no heartbeat within 3s on a quiet stream")
	}
}
