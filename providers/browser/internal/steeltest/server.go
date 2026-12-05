// Package steeltest is the fake Steel backend the provider's tests (and the
// runtime's run-loop tests) drive: sessions with scripted screenshots, an act
// log for at-most-once proofs, and failure injection for the ambiguous paths
// (start timeout, act timeout, session death).
package steeltest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// APIKey is the key the fake accepts.
const APIKey = "steel-test-key"

// Act is one recorded computer action (screenshots are not acts).
type Act struct {
	SessionID   string
	Action      string
	Coordinates []float64
	Text        string
	Keys        []string
	NumClicks   int
	DeltaX      float64
	DeltaY      float64
}

type fakeSession struct {
	status     string
	currentURL string
	frame      int
}

// Server is the fake backend.
type Server struct {
	mu       sync.Mutex
	srv      *httptest.Server
	sessions map[string]*fakeSession
	creates  []Create
	acts     []Act
	// frames are scripted screenshots served in order per session; the last
	// frame repeats once the script is exhausted.
	frames [][]byte
	// failure injection
	failStartStatus int
	failActStatus   int
	failActAt       int
	dispatches      int
}

// NewServer starts the fake.
func NewServer() *Server {
	s := &Server{sessions: make(map[string]*fakeSession)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the base URL to point the client at.
func (s *Server) URL() string { return s.srv.URL }

// Close stops the fake.
func (s *Server) Close() { s.srv.Close() }

// Dispatches reports how many backend mutations have happened (session
// creates, releases, and non-screenshot computer actions) — the conformance
// harness's dedupe-versus-resend counter.
func (s *Server) Dispatches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatches
}

// Create is what one session create asked for.
type Create struct {
	SessionID      string
	TimeoutMS      int
	Headless       *bool
	SessionContext json.RawMessage
}

// Creates returns the recorded session creates in order.
func (s *Server) Creates() []Create {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Create(nil), s.creates...)
}

// Acts returns the recorded computer actions in dispatch order.
func (s *Server) Acts() []Act {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Act, len(s.acts))
	copy(out, s.acts)
	return out
}

// ScriptFrames sets the screenshot frames served in order; the last repeats.
func (s *Server) ScriptFrames(frames ...[]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames = frames
}

// SetSessionURL sets what live-details reports as the active page URL.
func (s *Server) SetSessionURL(sessionID, url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[sessionID]; ok {
		sess.currentURL = url
	}
}

// FailStart makes every create respond with status until cleared (0).
func (s *Server) FailStart(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failStartStatus = status
}

// FailActAt makes the n-th recorded act (1-based, counted from now on) respond
// with status. The act IS recorded first — the ambiguity under test is the
// caller not learning the outcome, not the action being lost.
func (s *Server) FailActAt(n, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failActAt = len(s.acts) + n
	s.failActStatus = status
}

// KillSession marks a session released, as if it timed out or crashed.
func (s *Server) KillSession(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[sessionID]; ok {
		sess.status = "released"
	}
}

// Seed creates a live session directly, for tests that adopt one.
func (s *Server) Seed(sessionID, currentURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sessionID] = &fakeSession{status: "live", currentURL: currentURL}
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("steel-api-key") != APIKey {
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/sessions")
	switch {
	case path == "" && r.Method == http.MethodPost:
		s.handleCreate(w, r)
	case strings.HasSuffix(path, "/computer") && r.Method == http.MethodPost:
		s.handleComputer(w, r, strings.Trim(strings.TrimSuffix(path, "/computer"), "/"))
	case strings.HasSuffix(path, "/release") && r.Method == http.MethodPost:
		s.handleRelease(w, strings.Trim(strings.TrimSuffix(path, "/release"), "/"))
	case strings.HasSuffix(path, "/context") && r.Method == http.MethodGet:
		// A session's context names the session it came from, so a test can
		// tell which session seeded which.
		writeJSON(w, map[string]any{"cookies": []map[string]string{{"name": "sid", "value": strings.Trim(strings.TrimSuffix(path, "/context"), "/")}}})
	case strings.HasSuffix(path, "/live-details") && r.Method == http.MethodGet:
		s.handleLiveDetails(w, strings.Trim(strings.TrimSuffix(path, "/live-details"), "/"))
	case path != "" && r.Method == http.MethodGet:
		s.handleGet(w, strings.Trim(path, "/"))
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID      string          `json:"sessionId"`
		TimeoutMS      int             `json:"timeout"`
		Headless       *bool           `json:"headless"`
		SessionContext json.RawMessage `json:"sessionContext"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	s.mu.Lock()
	s.creates = append(s.creates, Create{SessionID: req.SessionID, TimeoutMS: req.TimeoutMS, Headless: req.Headless, SessionContext: req.SessionContext})
	if s.failStartStatus != 0 {
		status := s.failStartStatus
		// The ambiguous-create case: the session MAY exist. Model the worst case
		// for 5xx by creating it anyway, so an adopt-probe can find it.
		if status >= 500 && req.SessionID != "" {
			s.sessions[req.SessionID] = &fakeSession{status: "live"}
		}
		s.mu.Unlock()
		http.Error(w, `{"message":"injected start failure"}`, status)
		return
	}
	id := req.SessionID
	if id == "" {
		id = fmt.Sprintf("sess-%d", len(s.sessions)+1)
	}
	s.sessions[id] = &fakeSession{status: "live"}
	s.dispatches++
	s.mu.Unlock()

	writeSession(w, id, "live", s.srv.URL)
}

func (s *Server) handleGet(w http.ResponseWriter, id string) {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	var status string
	if ok {
		status = sess.status
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"message":"no such session"}`, http.StatusNotFound)
		return
	}
	writeSession(w, id, status, s.srv.URL)
}

func (s *Server) handleLiveDetails(w http.ResponseWriter, id string) {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	live := ok && sess.status == "live"
	var url string
	if ok {
		url = sess.currentURL
	}
	s.mu.Unlock()
	if !live {
		http.Error(w, `{"message":"session not live"}`, http.StatusNotFound)
		return
	}
	resp := map[string]any{"pages": []map[string]any{{"url": url}}}
	writeJSON(w, resp)
}

func (s *Server) handleRelease(w http.ResponseWriter, id string) {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	if ok {
		sess.status = "released"
		s.dispatches++
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"message":"no such session"}`, http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]any{"id": id, "status": "released"})
}

func (s *Server) handleComputer(w http.ResponseWriter, r *http.Request, id string) {
	var act struct {
		Action      string    `json:"action"`
		Coordinates []float64 `json:"coordinates"`
		Text        string    `json:"text"`
		Keys        []string  `json:"keys"`
		NumClicks   int       `json:"num_clicks"`
		DeltaX      float64   `json:"delta_x"`
		DeltaY      float64   `json:"delta_y"`
	}
	if err := json.NewDecoder(r.Body).Decode(&act); err != nil {
		http.Error(w, `{"message":"bad action"}`, http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	sess, ok := s.sessions[id]
	if !ok || sess.status != "live" {
		s.mu.Unlock()
		http.Error(w, `{"message":"session not live"}`, http.StatusNotFound)
		return
	}
	if act.Action == "take_screenshot" {
		frame := []byte("png-frame-0")
		if len(s.frames) > 0 {
			i := min(sess.frame, len(s.frames)-1)
			frame = s.frames[i]
			sess.frame++
		}
		s.mu.Unlock()
		writeJSON(w, map[string]any{"base64_image": base64.StdEncoding.EncodeToString(frame)})
		return
	}

	s.acts = append(s.acts, Act{
		SessionID: id, Action: act.Action, Coordinates: act.Coordinates,
		Text: act.Text, Keys: act.Keys, NumClicks: act.NumClicks,
		DeltaX: act.DeltaX, DeltaY: act.DeltaY,
	})
	s.dispatches++
	if s.failActAt != 0 && len(s.acts) == s.failActAt {
		status := s.failActStatus
		s.mu.Unlock()
		http.Error(w, `{"message":"injected act failure"}`, status)
		return
	}
	s.mu.Unlock()
	writeJSON(w, map[string]any{"output": "ok"})
}

func writeSession(w http.ResponseWriter, id, status, base string) {
	writeJSON(w, map[string]any{
		"id":               id,
		"status":           status,
		"sessionViewerUrl": base + "/viewer/" + id,
		"debugUrl":         "https://debug.steel.test/v1/sessions/" + id + "/player",
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
