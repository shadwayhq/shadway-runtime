package rest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func noSleep(context.Context, time.Duration) error { return nil }

func TestSendRetryRule(t *testing.T) {
	cases := []struct {
		name      string
		method    string
		statuses  []int
		wantCalls int32
		wantCode  connectors.Code
	}{
		{name: "get retries 503 then succeeds", method: http.MethodGet, statuses: []int{503, 200}, wantCalls: 2},
		{name: "post does not retry 500", method: http.MethodPost, statuses: []int{500, 200}, wantCalls: 1, wantCode: connectors.CodeUnknownOutcome},
		{name: "post retries 429", method: http.MethodPost, statuses: []int{429, 201}, wantCalls: 2},
		{name: "get gives up after attempts", method: http.MethodGet, statuses: []int{503, 503, 503, 503, 503}, wantCalls: 4, wantCode: connectors.CodeUnavailable},
		{name: "404 is not found", method: http.MethodGet, statuses: []int{404}, wantCalls: 1, wantCode: connectors.CodeNotFound},
		{name: "401 is rejected", method: http.MethodPost, statuses: []int{401}, wantCalls: 1, wantCode: connectors.CodeRejected},
		{name: "400 is bad input", method: http.MethodPost, statuses: []int{400}, wantCalls: 1, wantCode: connectors.CodeBadInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				w.WriteHeader(tc.statuses[min(int(n)-1, len(tc.statuses)-1)])
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer srv.Close()
			c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Sleep: noSleep}
			_, err := c.Send(context.Background(), Call{Method: tc.method, Path: "/x"})
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("calls = %d, want %d", got, tc.wantCalls)
			}
			if connectors.CodeOf(err) != tc.wantCode {
				t.Errorf("code = %q, want %q (%v)", connectors.CodeOf(err), tc.wantCode, err)
			}
		})
	}
}

func TestSendHonorsRetryAfterAndAccept(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()
	var waited time.Duration
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Sleep: func(_ context.Context, d time.Duration) error { waited = d; return nil }}
	resp, err := c.Send(context.Background(), Call{Method: http.MethodPost, Path: "/x", Accept: []int{http.StatusConflict}})
	if err != nil || resp.Status != http.StatusConflict {
		t.Fatalf("resp=%v err=%v", resp, err)
	}
	if waited != 7*time.Second {
		t.Errorf("waited %v, want the vendor's 7s", waited)
	}
}

func TestSendResponseCeiling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, MaxResponseBytes: 1024, Sleep: noSleep}
	if _, err := c.Send(context.Background(), Call{Method: http.MethodGet, Path: "/"}); connectors.CodeOf(err) != connectors.CodeUnavailable {
		t.Fatalf("err = %v", err)
	}
}

func TestSendDialFailureIsNotDispatched(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c := &Client{HTTP: &http.Client{}, BaseURL: "http://" + addr, Attempts: 1, Sleep: noSleep}
	_, err = c.Send(context.Background(), Call{Method: http.MethodPost, Path: "/"})
	var cerr *connectors.Error
	if !errors.As(err, &cerr) || cerr.Code != connectors.CodeUnavailable || !cerr.Retryable {
		t.Fatalf("err = %v, want retryable unavailable", err)
	}
}

func TestMapErrorPromotesServerErrorForWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }))
	defer srv.Close()
	c := &Client{HTTP: srv.Client(), BaseURL: srv.URL, Sleep: noSleep, MapError: func(int, http.Header, []byte) *connectors.Error {
		return connectors.Errorf(connectors.CodeUnavailable, "vendor down")
	}}
	if _, err := c.Send(context.Background(), Call{Method: http.MethodPost, Path: "/"}); connectors.CodeOf(err) != connectors.CodeUnknownOutcome {
		t.Fatalf("err = %v", err)
	}
}

func TestGate(t *testing.T) {
	g := NewGate(1000, 2, 1)
	now := time.Unix(0, 0)
	g.now = func() time.Time { return now }
	if g.take() != 0 || g.take() != 0 {
		t.Fatal("burst of two should pass")
	}
	if g.take() == 0 {
		t.Fatal("third immediate request should wait")
	}
	g = NewGate(1000, 10, 1)
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	{
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := g.Acquire(ctx); err == nil {
			t.Error("concurrency of one should block a second holder")
		}
		release()
	}
	gates := NewGates()
	if gates.For("a", 1, 1, 1) != gates.For("a", 5, 5, 5) || gates.For("a", 1, 1, 1) == gates.For("b", 1, 1, 1) {
		t.Error("gates are per connection")
	}
}

func TestCollect(t *testing.T) {
	pages := map[string]Page[int]{"": {Items: []int{1, 2}, Next: "p2"}, "p2": {Items: []int{3, 4}, Next: "p3"}, "p3": {Items: []int{5}}}
	fetch := func(_ context.Context, next string) (Page[int], error) { return pages[next], nil }
	all, truncated, err := Collect(context.Background(), 0, fetch)
	if err != nil || truncated || len(all) != 5 {
		t.Fatalf("all=%v truncated=%v err=%v", all, truncated, err)
	}
	some, truncated, _ := Collect(context.Background(), 3, fetch)
	if len(some) != 3 || !truncated {
		t.Fatalf("some=%v truncated=%v", some, truncated)
	}
}
