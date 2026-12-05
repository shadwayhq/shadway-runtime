package steel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDOMSnapshotDecodesElements(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sessions/s1/dom" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{
			"url": "https://portal.example.com/login",
			"text": "Sign in",
			"elements": [{
				"handle": "field-1", "frameOrigin": "https://portal.example.com",
				"role": "textbox", "name": "Password", "inputType": "password",
				"editable": true, "visible": true,
				"x": 40, "y": 60, "width": 200, "height": 24
			}]
		}`))
	}))
	defer srv.Close()

	c, err := NewClient(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.DOMSnapshot(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if snap.URL != "https://portal.example.com/login" || snap.Text != "Sign in" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Elements) != 1 {
		t.Fatalf("elements = %d, want 1", len(snap.Elements))
	}
	el := snap.Elements[0]
	if el.Handle != "field-1" || el.FrameOrigin != "https://portal.example.com" ||
		!el.Editable || !el.Visible || el.InputType != "password" ||
		el.X != 40 || el.Width != 200 {
		t.Fatalf("element = %+v", el)
	}
}

func TestDOMSnapshotUnavailableIsClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	c, err := NewClient(Config{APIKey: "k", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.DOMSnapshot(context.Background(), "s1")
	if err == nil {
		t.Fatal("missing endpoint did not error")
	}
	if !IsDOMUnavailable(err) {
		t.Fatalf("404 not classified as DOM unavailable: %v", err)
	}
	// A transient 5xx is a failure, not a definitive absence.
	if IsDOMUnavailable(&APIError{StatusCode: 503}) {
		t.Fatal("503 classified as DOM unavailable")
	}
}
