package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResendSender(t *testing.T) {
	if NewResendSender("", "Shadway <n@example.com>") != nil || NewResendSender("key", "") != nil {
		t.Fatal("sender built without a key or from address")
	}
	var gotKey, gotAuth string
	var body map[string]any
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotAuth = r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := NewResendSender("re_test", "Shadway <n@example.com>")
	s.endpoint = srv.URL

	m := Message{To: "ada@example.com", Subject: "Hi", Text: "t", HTML: "<p>h</p>", IdempotencyKey: "notify:evt_1:user_1"}
	if err := s.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if gotKey != "notify:evt_1:user_1" || gotAuth != "Bearer re_test" {
		t.Fatalf("headers: key %q auth %q", gotKey, gotAuth)
	}
	if body["from"] != "Shadway <n@example.com>" || body["subject"] != "Hi" || body["html"] != "<p>h</p>" {
		t.Fatalf("body = %v", body)
	}

	status = http.StatusUnprocessableEntity
	var sendErr *SendError
	if err := s.Send(context.Background(), m); !errors.As(err, &sendErr) || !sendErr.Permanent() {
		t.Fatalf("422 err = %v, want a permanent SendError", err)
	}
}
