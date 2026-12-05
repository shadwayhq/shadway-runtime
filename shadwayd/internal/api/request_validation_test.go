package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestValidationRejectsUnknownJSONProperty(t *testing.T) {
	runs := 0
	h := validateRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		runs++
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPatch, "/v1/organization", strings.NewReader(`{"name":"Acme","bogus":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || runs != 0 {
		t.Fatalf("status=%d runs=%d body=%s", rec.Code, runs, rec.Body.String())
	}
}

func TestRequestValidationPreservesValidBodyForHandler(t *testing.T) {
	var got string
	h := validateRequests(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
		w.WriteHeader(http.StatusOK)
	}))
	body := `{"name":"Acme"}`
	req := httptest.NewRequest(http.MethodPatch, "/v1/organization", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || got != body {
		t.Fatalf("status=%d body after validation=%q", rec.Code, got)
	}
}
