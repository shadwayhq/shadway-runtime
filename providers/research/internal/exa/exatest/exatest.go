// Package exatest is a scriptable in-process stand-in for the Exa API. Tests
// register a canned JSON body per endpoint; the server records the requests it
// received so a test can assert what the channel dispatched. It exists so the
// research provider's tests never touch the network and stay deterministic.
package exatest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
)

// APIKey is the key the fake accepts; a request carrying any other x-api-key is
// rejected 401, so a test can prove the channel sends the configured key.
const APIKey = "sk_exatest"

// Server is a fake Exa endpoint. Construct with New, close with Close.
type Server struct {
	srv *httptest.Server

	mu         sync.Mutex
	responses  map[string]any
	dispatched []Dispatch
}

// Dispatch is one request the fake received: the endpoint path and the decoded
// JSON body.
type Dispatch struct {
	Path string
	Body map[string]any
}

// New starts a fake server with responses registered for the given paths (for
// example "/search"). Register bodies with Respond before the calls run.
func New() *Server {
	s := &Server{responses: make(map[string]any)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the base URL to hand the client's Config.BaseURL.
func (s *Server) URL() string { return s.srv.URL }

// Close shuts the server down.
func (s *Server) Close() { s.srv.Close() }

// Respond registers the JSON body the fake returns for one endpoint path.
func (s *Server) Respond(path string, body any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responses[path] = body
}

// Dispatches returns the requests the fake received, in order.
func (s *Server) Dispatches() []Dispatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Dispatch, len(s.dispatched))
	copy(out, s.dispatched)
	return out
}

// Count is the number of requests the fake has received — the mutation counter
// providertest.Spec.Dispatches expects.
func (s *Server) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dispatched)
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") != APIKey {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)

	s.mu.Lock()
	s.dispatched = append(s.dispatched, Dispatch{Path: r.URL.Path, Body: body})
	resp, ok := s.responses[r.URL.Path]
	s.mu.Unlock()

	if !ok {
		http.Error(w, `{"error":"no scripted response"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
