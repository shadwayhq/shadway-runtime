// Package retelltest is the fake Retell backend the phone provider's tests run
// against: an httptest server speaking the endpoints internal/retell calls, plus
// a webhook-delivery signer that exercises the REAL verifier. It counts real
// call placements so the conformance harness can prove one logical call is one
// dispatch, holds imported-number state so the connect tests can drive
// bind/detach/remove, and lets a test script the next placement to fail.
package retelltest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// APIKey is the key the fake expects and signs webhook deliveries with (Retell
// signs with the account API key itself).
const APIKey = "key_retelltest"

// call is the fake's record of one placed call.
type call struct {
	id       string
	status   string
	summary  string
	metadata map[string]string
	from, to string
}

// Server is the fake backend. Placements succeed with a generated call id unless
// a failure is scripted; get-call returns whatever state a test set.
type Server struct {
	httpServer *httptest.Server

	mu         sync.Mutex
	dispatches int
	attempts   int
	seq        int
	byID       map[string]*call
	numbers    map[string]*retell.Number
	callFail   []int // FIFO HTTP statuses to fail the next placements with
	stops      []string
	updates    map[string][]retell.UpdateLiveCallRequest

	lastCreateBody []byte
}

// NewServer starts the fake.
func NewServer() *Server {
	s := &Server{
		byID:    make(map[string]*call),
		numbers: make(map[string]*retell.Number),
		updates: make(map[string][]retell.UpdateLiveCallRequest),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/create-phone-call", s.handleCreateCall)
	mux.HandleFunc("GET /v2/get-call/{id}", s.handleGetCall)
	mux.HandleFunc("POST /v2/stop-call/{id}", s.handleStopCall)
	mux.HandleFunc("PATCH /v2/update-live-call/{id}", s.handleUpdateLiveCall)
	mux.HandleFunc("POST /import-phone-number", s.handleImportNumber)
	mux.HandleFunc("PATCH /update-phone-number/{e164}", s.handleUpdateNumber)
	mux.HandleFunc("GET /get-phone-number/{e164}", s.handleGetNumber)
	mux.HandleFunc("DELETE /delete-phone-number/{e164}", s.handleDeleteNumber)
	s.httpServer = httptest.NewServer(mux)
	return s
}

// URL is the base URL to hand the client under test.
func (s *Server) URL() string { return s.httpServer.URL }

// Close shuts the fake down.
func (s *Server) Close() { s.httpServer.Close() }

// Dispatches reports how many placements SUCCEEDED — the ground truth the
// conformance replay proof compares against (a scripted failure does not count).
func (s *Server) Dispatches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatches
}

// Attempts reports how many create-call POSTs reached the backend AT ALL,
// including failures — the ground truth for the strict no-redial proof, which
// requires exactly one POST per operation id even across a replay after an
// ambiguous outcome.
func (s *Server) Attempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

// SeedCall inserts a pre-existing placed call, so a get-call resolves without a
// prior placement. Tests exercising get_call against a known id use it.
func (s *Server) SeedCall(id, status, summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[id] = &call{id: id, status: status, summary: summary}
}

// SetCallStatus scripts the status a get-call returns for a call id.
func (s *Server) SetCallStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.byID[id]; ok {
		c.status = status
	}
}

// LastCreateBody returns the raw JSON body of the most recent create-call POST.
// A test that must prove what actually went on the wire, such as how a protected
// projection was encoded, reads it here rather than through a decoded struct.
func (s *Server) LastCreateBody() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.lastCreateBody...)
}

// FailNextCall makes the next placement fail with the given HTTP status.
func (s *Server) FailNextCall(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callFail = append(s.callFail, status)
}

// SignDelivery builds the signed header for one webhook delivery body, so tests
// drive the provider's REAL verification path.
func (s *Server) SignDelivery(body []byte, at time.Time) http.Header {
	hdr := http.Header{}
	hdr.Set("X-Retell-Signature", retell.SignWebhook(APIKey, body, at))
	return hdr
}

func (s *Server) handleCreateCall(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing api key")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "unreadable request body")
		return
	}
	var req retell.CreateCallRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	s.lastCreateBody = body
	if len(s.callFail) > 0 {
		status := s.callFail[0]
		s.callFail = s.callFail[1:]
		writeErr(w, status, "scripted failure")
		return
	}
	s.seq++
	s.dispatches++
	c := &call{
		id: fmt.Sprintf("call_%d", s.seq), status: "registered",
		metadata: req.Metadata, from: req.FromNumber, to: req.ToNumber,
	}
	s.byID[c.id] = c
	writeJSON(w, http.StatusCreated, map[string]any{"call_id": c.id, "call_status": c.status})
}

func (s *Server) handleGetCall(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing api key")
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	c, ok := s.byID[id]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "call not found")
		return
	}
	out := map[string]any{"call_id": c.id, "call_status": c.status}
	if c.summary != "" {
		out["call_analysis"] = map[string]any{"call_summary": c.summary}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleStopCall(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing api key")
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	c, ok := s.byID[id]
	if ok {
		c.status = "ended"
		s.stops = append(s.stops, id)
	}
	s.mu.Unlock()
	if !ok {
		// A call the fake never placed: 404, so the driver's idempotent-on-404
		// path is exercised.
		writeErr(w, http.StatusNotFound, "call not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUpdateLiveCall(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing api key")
		return
	}
	id := r.PathValue("id")
	var req retell.UpdateLiveCallRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad request body")
		return
	}
	s.mu.Lock()
	_, ok := s.byID[id]
	if ok {
		s.updates[id] = append(s.updates[id], req)
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "call not found")
		return
	}
	// Retell answers a live update with 200 {"success": true}, not an empty 204.
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// Stops returns the call ids stopped through stop-call, in order.
func (s *Server) Stops() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.stops)
}

// LiveUpdates returns the live-call updates pushed to a call id, in order.
func (s *Server) LiveUpdates(id string) []retell.UpdateLiveCallRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.updates[id])
}

func (s *Server) handleImportNumber(w http.ResponseWriter, r *http.Request) {
	var req retell.ImportNumberRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	// Faithful to Retell: importing a number the account already holds is a 400,
	// not an upsert — the client's adoptive import reads it back instead.
	if _, exists := s.numbers[req.PhoneNumber]; exists {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Phone number already exists."})
		return
	}
	n := &retell.Number{PhoneNumber: req.PhoneNumber, Nickname: req.Nickname}
	s.numbers[req.PhoneNumber] = n
	out := *n
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleUpdateNumber(w http.ResponseWriter, r *http.Request) {
	e164 := r.PathValue("e164")
	var req retell.UpdateNumberRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	n, ok := s.numbers[e164]
	if ok {
		n.InboundAgents, n.OutboundAgents = req.InboundAgents, req.OutboundAgents
	}
	var out retell.Number
	if ok {
		out = *n
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "number not found")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetNumber(w http.ResponseWriter, r *http.Request) {
	e164 := r.PathValue("e164")
	s.mu.Lock()
	n, ok := s.numbers[e164]
	var out retell.Number
	if ok {
		out = *n
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "number not found")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteNumber(w http.ResponseWriter, r *http.Request) {
	e164 := r.PathValue("e164")
	s.mu.Lock()
	_, existed := s.numbers[e164]
	delete(s.numbers, e164)
	s.mu.Unlock()
	if !existed {
		writeErr(w, http.StatusNotFound, "number not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// NumberE164s returns the numbers the fake currently holds imported, for release
// assertions.
func (s *Server) NumberE164s() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.numbers))
	for e164 := range s.numbers {
		out = append(out, e164)
	}
	slices.Sort(out)
	return out
}

// OutboundAgent returns the outbound agent bound to a number, or "" — the binding
// verification the connect tests read.
func (s *Server) OutboundAgent(e164 string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.numbers[e164]
	if !ok || len(n.OutboundAgents) == 0 {
		return ""
	}
	return n.OutboundAgents[0].AgentID
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"message": message})
}
