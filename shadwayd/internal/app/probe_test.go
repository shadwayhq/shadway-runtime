package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeHandler(t *testing.T) {
	down := func(context.Context) error { return errors.New("down") }
	up := func(context.Context) error { return nil }
	cases := []struct {
		name       string
		probes     []func(context.Context) error
		path       string
		wantStatus int
	}{
		{name: "healthz ignores the database", probes: []func(context.Context) error{down}, path: "/healthz", wantStatus: http.StatusOK},
		{name: "readyz ready", probes: []func(context.Context) error{up, up}, path: "/readyz", wantStatus: http.StatusOK},
		{name: "readyz not ready", probes: []func(context.Context) error{up, down}, path: "/readyz", wantStatus: http.StatusServiceUnavailable},
		{name: "nothing else is served", probes: []func(context.Context) error{up}, path: "/v1/mandates", wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			ProbeHandler(tc.probes).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s = %d, want %d", tc.path, rec.Code, tc.wantStatus)
			}
		})
	}
}
