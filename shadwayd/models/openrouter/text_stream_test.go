package openrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlanStreamsTextBeforeCompletion(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if body["stream"] != true || body["tool_choice"] != nil {
			t.Error("expected streaming with optional tools")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	driver, err := New("test", WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	observed := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := driver.Plan(ctx, modeldriver.Request{Model: "test", Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "Hello"}}, OnText: func(delta string) error { observed <- delta; return nil }})
		done <- err
	}()
	select {
	case text := <-observed:
		if text != "Hello" {
			t.Fatal(text)
		}
	case err := <-done:
		t.Fatalf("completed before text: %v", err)
	case <-ctx.Done():
		t.Fatal("text was buffered")
	}
	cancel()
	<-done
}
