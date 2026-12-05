// Package resendtest is the fake Resend backend the email provider's tests run
// against: an httptest server speaking the endpoints internal/resend calls,
// plus a webhook-delivery signer that exercises the REAL verifier. It enforces
// Resend's idempotency-key dedupe (a repeated key with a matching payload
// returns the first id without a second send), counts real sends so the
// conformance harness can prove one logical send is one dispatch, and holds
// flippable domain state so the connect tests can drive verification.
package resendtest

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

	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// WebhookSecret is the whsec the fake signs deliveries with (base64
// "test-secret-32-bytes-long-enough").
const WebhookSecret = "whsec_dGVzdC1zZWNyZXQtMzItYnl0ZXMtbG9uZy1lbm91Z2g="

// sentEmail is the fake's record of one accepted send.
type sentEmail struct {
	id        string
	rfcID     string
	lastEvent string
	payload   string // canonical request bytes, for idempotency-mismatch detection
}

// Server is the fake backend. Zero-value scripting sends succeed with a
// generated id; tests script RFC ids, delivery events, domain state, and
// failures as needed.
type Server struct {
	httpServer *httptest.Server

	mu         sync.Mutex
	dispatches int
	seq        int
	byKey      map[string]*sentEmail // idempotency key → accepted send
	byID       map[string]*sentEmail // resend id → accepted send
	domains    map[string]*resend.Domain
	webhooks   map[string]*resend.WebhookEndpoint
	received   map[string]resend.Received
	sendFail   []int // FIFO HTTP statuses to fail the next sends with
	failName   []string
}

// NewServer starts the fake.
func NewServer() *Server {
	s := &Server{
		byKey:    make(map[string]*sentEmail),
		byID:     make(map[string]*sentEmail),
		domains:  make(map[string]*resend.Domain),
		webhooks: make(map[string]*resend.WebhookEndpoint),
		received: make(map[string]resend.Received),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /emails", s.handleSend)
	mux.HandleFunc("GET /emails/{id}", s.handleGetEmail)
	mux.HandleFunc("GET /emails/receiving/{id}", s.handleGetReceived)
	mux.HandleFunc("POST /domains", s.handleCreateDomain)
	mux.HandleFunc("GET /domains/{id}", s.handleGetDomain)
	mux.HandleFunc("POST /domains/{id}/verify", s.handleVerifyDomain)
	mux.HandleFunc("DELETE /domains/{id}", s.handleDeleteDomain)
	mux.HandleFunc("POST /webhooks", s.handleCreateWebhook)
	mux.HandleFunc("GET /webhooks", s.handleListWebhooks)
	mux.HandleFunc("PATCH /webhooks/{id}", s.handleUpdateWebhook)
	s.httpServer = httptest.NewServer(mux)
	return s
}

// URL is the base URL to hand the client under test.
func (s *Server) URL() string { return s.httpServer.URL }

// Close shuts the fake down.
func (s *Server) Close() { s.httpServer.Close() }

// Dispatches reports how many real sends reached the backend — the ground truth
// the idempotency proofs compare against. A deduped replay does not increment
// it.
func (s *Server) Dispatches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatches
}

// SetRFCMessageID scripts the RFC 5322 Message-ID a GET returns for a resend id,
// so the enrichment path has something to resolve.
func (s *Server) SetRFCMessageID(id, rfcID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.byID[id]; ok {
		e.rfcID = rfcID
	}
}

// SeedEmail inserts a pre-existing accepted send (as if it had been sent
// earlier), so a GET by id resolves without a prior send call. Tests that
// exercise get_delivery or reconciliation against a known id use it.
func (s *Server) SeedEmail(id, lastEvent, rfcID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[id] = &sentEmail{id: id, lastEvent: lastEvent, rfcID: rfcID}
}

// SetLastEvent scripts the delivery event a GET returns for a resend id.
func (s *Server) SetLastEvent(id, lastEvent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.byID[id]; ok {
		e.lastEvent = lastEvent
	}
}

// FailNextSend makes the next send fail with the given status and Resend error
// name (e.g. 409 "concurrent_idempotent_requests").
func (s *Server) FailNextSend(status int, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendFail = append(s.sendFail, status)
	s.failName = append(s.failName, name)
}

// SetDomain scripts the state a domain GET returns.
func (s *Server) SetDomain(d resend.Domain) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := d
	s.domains[d.ID] = &copy
}

// SignDelivery builds the signed Svix headers for one delivery body, so tests
// drive the provider's REAL verification path.
func (s *Server) SignDelivery(id string, body []byte, at time.Time) http.Header {
	ts := strconv.FormatInt(at.Unix(), 10)
	sig, err := resend.SignWebhook(WebhookSecret, id, ts, body)
	if err != nil {
		panic(fmt.Sprintf("resendtest: sign delivery: %v", err))
	}
	hdr := http.Header{}
	hdr.Set("svix-id", id)
	hdr.Set("svix-timestamp", ts)
	hdr.Set("svix-signature", sig)
	return hdr
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing_api_key", "missing api key")
		return
	}
	var req resend.SendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "validation_error", "bad request body")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	payload := canonical(req)

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.sendFail) > 0 {
		status, name := s.sendFail[0], s.failName[0]
		s.sendFail, s.failName = s.sendFail[1:], s.failName[1:]
		writeErr(w, status, name, "scripted failure")
		return
	}

	if key != "" {
		if existing, ok := s.byKey[key]; ok {
			if existing.payload != payload {
				// Same key, different payload: Resend's definitive 409.
				writeErr(w, http.StatusConflict, resend.ErrNameInvalidIdempotent,
					"same idempotency key used with a different request payload")
				return
			}
			// Deduped: return the original id WITHOUT a second dispatch.
			writeJSON(w, http.StatusOK, map[string]any{"id": existing.id})
			return
		}
	}

	s.seq++
	s.dispatches++
	e := &sentEmail{id: fmt.Sprintf("re_%d", s.seq), lastEvent: "sent", payload: payload}
	s.byID[e.id] = e
	if key != "" {
		s.byKey[key] = e
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": e.id})
}

func (s *Server) handleGetEmail(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		writeErr(w, http.StatusUnauthorized, "missing_api_key", "missing api key")
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	e, ok := s.byID[id]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "email not found")
		return
	}
	out := map[string]any{"object": "email", "id": e.id, "last_event": e.lastEvent}
	if e.rfcID != "" {
		out["message_id"] = e.rfcID
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateDomain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.seq++
	d := &resend.Domain{
		ID:     fmt.Sprintf("dom_%d", s.seq),
		Name:   body.Name,
		Status: resend.DomainNotStarted,
		Records: []resend.DNSRecord{
			{Record: "DKIM", Name: "resend._domainkey", Type: "TXT", Value: "p=MIGf...", TTL: "Auto", Status: "not_started"},
			{Record: "SPF", Name: "send", Type: "MX", Value: "feedback-smtp.resend.com", TTL: "Auto", Priority: 10, Status: "not_started"},
		},
	}
	s.domains[d.ID] = d
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleGetDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	d, ok := s.domains[id]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "domain not found")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleVerifyDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	d, ok := s.domains[id]
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "domain not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "domain", "id": d.ID})
}

func (s *Server) handleDeleteDomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	_, existed := s.domains[id]
	delete(s.domains, id)
	s.mu.Unlock()
	if !existed {
		writeErr(w, http.StatusNotFound, "not_found", "domain not found")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleCreateWebhook(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Endpoint string   `json:"endpoint"`
		Events   []string `json:"events"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("wh_%d", s.seq)
	s.webhooks[id] = &resend.WebhookEndpoint{
		ID: id, Endpoint: body.Endpoint, Events: body.Events, SigningSecret: WebhookSecret,
	}
	ep := *s.webhooks[id]
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, ep)
}

func (s *Server) handleListWebhooks(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	list := make([]resend.WebhookEndpoint, 0, len(s.webhooks))
	for _, ep := range s.webhooks {
		list = append(list, *ep)
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"data": list})
}

func (s *Server) handleUpdateWebhook(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Endpoint string   `json:"endpoint"`
		Events   []string `json:"events"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	ep, ok := s.webhooks[id]
	if ok {
		ep.Endpoint, ep.Events = body.Endpoint, body.Events
	}
	s.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "webhook not found")
		return
	}
	writeJSON(w, http.StatusOK, *ep)
}

// canonical renders a send request as stable bytes for idempotency comparison.
func canonical(req resend.SendRequest) string {
	return strings.Join([]string{
		req.From,
		strings.Join(req.To, ","),
		strings.Join(req.CC, ","),
		strings.Join(req.BCC, ","),
		req.ReplyTo, req.Subject, req.HTML, req.Text,
	}, "\x00")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, name, message string) {
	writeJSON(w, status, map[string]any{"statusCode": status, "name": name, "message": message})
}

// DomainIDs returns the ids of every domain the fake currently holds, for
// release assertions.
func (s *Server) DomainIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.domains))
	for id := range s.domains {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// SeedReceived stores an email the fake received, for GetReceived to read.
func (s *Server) SeedReceived(r resend.Received) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received[r.ID] = r
}

func (s *Server) handleGetReceived(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	got, ok := s.received[r.PathValue("id")]
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"name":"not_found","message":"no such email"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(got)
}
