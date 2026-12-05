// Package composiotest is the fake vendor backend the mailbox provider's tests
// run against: an httptest server speaking the same endpoints internal/composio
// calls, plus a webhook-delivery signer that exercises the REAL verifier. It
// records every call so tests assert on exact wire traffic, and it counts
// mutating tool executions so the conformance harness can prove idempotency
// (one logical send = one backend dispatch, however many times the channel is
// replayed).
package composiotest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
)

// WebhookSecret is the whsec the fake signs deliveries with (base64 "test-secret-32-bytes-long-enough").
const WebhookSecret = "whsec_dGVzdC1zZWNyZXQtMzItYnl0ZXMtbG9uZy1lbm91Z2g="

// ExecuteCall is one recorded tool execution.
type ExecuteCall struct {
	Slug    string
	Request composio.ExecuteRequest
}

// TriggerCall is one recorded trigger upsert.
type TriggerCall struct {
	Slug    string
	Request composio.TriggerUpsertRequest
}

// Server is the fake backend. Zero-value scripting means every call
// succeeds with an empty data object; tests script per-slug responses and
// failures as needed.
type Server struct {
	httpServer *httptest.Server

	mu         sync.Mutex
	executes   []ExecuteCall
	triggers   []TriggerCall
	links      []composio.LinkRequest
	deletes    []string                    // connection ids passed to DELETE
	accounts   map[string]map[string]any   // scripted connected-account state by id
	responses  map[string][]map[string]any // FIFO per slug
	lastServed map[string]map[string]any   // re-served when the queue is empty
	failures   map[string][]int            // FIFO per slug: HTTP statuses to fail with
	unhandled  map[string]bool             // slug → respond {successful:false}
	mutating   map[string]bool
	dispatches int
}

// NewServer starts the fake. mutatingSlugs are the tool slugs that count as
// real backend effects for Dispatches — the provider's send/reply slugs.
func NewServer(mutatingSlugs ...string) *Server {
	s := &Server{
		accounts:   make(map[string]map[string]any),
		responses:  make(map[string][]map[string]any),
		lastServed: make(map[string]map[string]any),
		failures:   make(map[string][]int),
		unhandled:  make(map[string]bool),
		mutating:   make(map[string]bool, len(mutatingSlugs)),
	}
	for _, slug := range mutatingSlugs {
		s.mutating[slug] = true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tools/execute/{slug}", s.handleExecute)
	mux.HandleFunc("POST /connected_accounts/link", s.handleLink)
	mux.HandleFunc("GET /connected_accounts/{id}", s.handleGetAccount)
	mux.HandleFunc("DELETE /connected_accounts/{id}", s.handleDeleteAccount)
	mux.HandleFunc("POST /trigger_instances/{slug}/upsert", s.handleTriggerUpsert)
	s.httpServer = httptest.NewServer(mux)
	return s
}

// URL is the base URL to hand the client under test.
func (s *Server) URL() string { return s.httpServer.URL }

// Close shuts the fake down.
func (s *Server) Close() { s.httpServer.Close() }

// Respond scripts the data payload for the next execution of slug. Multiple
// calls queue FIFO; once the queue is exhausted, the most recently served
// payload repeats (so a re-read after a scripted call needs no re-scripting).
func (s *Server) Respond(slug string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responses[slug] = append(s.responses[slug], data)
}

// FailNext makes the next execution of slug fail with the given HTTP status
// (before any scripted Respond payload is consumed).
func (s *Server) FailNext(slug string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[slug] = append(s.failures[slug], status)
}

// RespondUnsuccessful makes executions of slug round-trip cleanly but report
// successful=false (a definitive vendor-side failure).
func (s *Server) RespondUnsuccessful(slug string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unhandled[slug] = true
}

// Dispatches reports how many mutating tool executions reached the backend —
// the ground truth the idempotency proofs compare against.
func (s *Server) Dispatches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatches
}

// ExecuteCalls returns the recorded executions of slug ("" = all).
func (s *Server) ExecuteCalls(slug string) []ExecuteCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ExecuteCall
	for _, c := range s.executes {
		if slug == "" || c.Slug == slug {
			out = append(out, c)
		}
	}
	return out
}

// TriggerCalls returns the recorded trigger upserts.
func (s *Server) TriggerCalls() []TriggerCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.triggers)
}

// LinkCalls returns the recorded link-session requests.
func (s *Server) LinkCalls() []composio.LinkRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.links)
}

// SetAccount scripts the connected-account state a GET returns for id. An id
// that is never set (or has been deleted) yields a 404, so tests exercise both
// the health read and the not-found path.
func (s *Server) SetAccount(id string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[id] = data
}

// Deletes returns the connection ids passed to DELETE, in order.
func (s *Server) Deletes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.deletes)
}

// SignDelivery builds the signed webhook headers for one delivery body, so
// tests drive the provider's REAL verification path.
func (s *Server) SignDelivery(id string, body []byte, at time.Time) http.Header {
	ts := strconv.FormatInt(at.Unix(), 10)
	sig, err := composio.SignWebhook(WebhookSecret, id, ts, body)
	if err != nil {
		panic(fmt.Sprintf("composiotest: sign delivery: %v", err))
	}
	hdr := http.Header{}
	hdr.Set("webhook-id", id)
	hdr.Set("webhook-timestamp", ts)
	hdr.Set("webhook-signature", sig)
	return hdr
}

func (s *Server) handleExecute(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	var req composio.ExecuteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	if r.Header.Get("x-api-key") == "" {
		http.Error(w, "missing api key", http.StatusUnauthorized)
		return
	}

	s.mu.Lock()
	if statuses := s.failures[slug]; len(statuses) > 0 {
		status := statuses[0]
		s.failures[slug] = statuses[1:]
		s.mu.Unlock()
		http.Error(w, "scripted failure", status)
		return
	}
	s.executes = append(s.executes, ExecuteCall{Slug: slug, Request: req})
	if s.mutating[slug] {
		s.dispatches++
	}
	if s.unhandled[slug] {
		s.mu.Unlock()
		writeJSON(w, map[string]any{"successful": false, "error": "scripted vendor failure", "data": map[string]any{}})
		return
	}
	var data map[string]any
	if queue := s.responses[slug]; len(queue) > 0 {
		data = queue[0]
		s.responses[slug] = queue[1:]
		s.lastServed[slug] = data
	} else if last, ok := s.lastServed[slug]; ok {
		data = last
	} else {
		data = map[string]any{}
	}
	s.mu.Unlock()

	writeJSON(w, map[string]any{"successful": true, "data": data, "log_id": "log_fake"})
}

func (s *Server) handleLink(w http.ResponseWriter, r *http.Request) {
	var req composio.LinkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.links = append(s.links, req)
	n := len(s.links)
	s.mu.Unlock()
	if req.AuthConfigID == "" || req.UserID == "" {
		// The real backend rejects a link without an auth config or user; the
		// fake must not be more permissive than production.
		http.Error(w, `{"error":{"message":"auth_config_id and user_id are required"}}`, http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, composio.LinkResponse{
		RedirectURL:        s.httpServer.URL + "/auth/link-" + strconv.Itoa(n),
		LinkToken:          "lt_" + strconv.Itoa(n),
		ExpiresAt:          "2026-01-01T00:00:00Z",
		ConnectedAccountID: "ca_fake_" + strings.ToLower(req.AuthConfigID) + "_" + strconv.Itoa(n),
	})
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") == "" {
		http.Error(w, "missing api key", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	data, ok := s.accounts[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "connected account not found", http.StatusNotFound)
		return
	}
	// The real endpoint answers with the account at the top level, not under
	// a data envelope.
	writeJSON(w, data)
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") == "" {
		http.Error(w, "missing api key", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	_, existed := s.accounts[id]
	delete(s.accounts, id)
	s.deletes = append(s.deletes, id)
	s.mu.Unlock()
	if !existed {
		// Already gone: the backend reports not-found, and the client treats it
		// as success (idempotent release).
		http.Error(w, "connected account not found", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTriggerUpsert(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	var req composio.TriggerUpsertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.triggers = append(s.triggers, TriggerCall{Slug: slug, Request: req})
	n := len(s.triggers)
	s.mu.Unlock()
	writeJSON(w, composio.TriggerUpsertResponse{TriggerID: "ti_fake_" + strconv.Itoa(n)})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
