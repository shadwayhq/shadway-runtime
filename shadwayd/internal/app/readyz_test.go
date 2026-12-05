package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadinessHandler(t *testing.T) {
	okProbe := func(context.Context) error { return nil }
	failProbe := func(context.Context) error { return errors.New("system database unreachable") }

	cases := []struct {
		name     string
		probes   []func(context.Context) error
		wantCode int
	}{
		{
			name:     "no probes is ready",
			probes:   nil,
			wantCode: http.StatusOK,
		},
		{
			name:     "all probes pass",
			probes:   []func(context.Context) error{okProbe, okProbe},
			wantCode: http.StatusOK,
		},
		{
			// A both-mode instance whose app database is fine but whose DBOS system
			// database is down must not report ready.
			name:     "any probe fails is not ready",
			probes:   []func(context.Context) error{okProbe, failProbe},
			wantCode: http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/readyz", nil)

			readinessHandler(tc.probes)(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
		})
	}
}

func TestReadinessHandlerShortCircuits(t *testing.T) {
	var secondRan bool
	probes := []func(context.Context) error{
		func(context.Context) error { return errors.New("first fails") },
		func(context.Context) error { secondRan = true; return nil },
	}

	rec := httptest.NewRecorder()
	readinessHandler(probes)(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

	if secondRan {
		t.Fatal("second probe ran after the first failed; readiness must short-circuit")
	}
}
