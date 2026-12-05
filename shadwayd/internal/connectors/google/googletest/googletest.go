// Package googletest is an in-memory Google Workspace for connector tests:
// an httptest server answering the Sheets v4, Drive v3 (with multipart
// upload, changes and push channels), Gmail v1 and Calendar v3 endpoints the
// Google connectors use, with response shapes recorded from the live APIs.
// It counts effects so the conformance suite can prove one dispatch per
// idempotency key, and can inject failures.
//
// Like providertest, it is a non-test package imported only from tests.
package googletest

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Token is the access token the fake accepts.
const Token = "google-fake-access-token-3a9d"

// File is a Drive file.
type File struct {
	ID       string
	Name     string
	MimeType string
	Parents  []string
	AppProps map[string]string
	Content  []byte
	Version  int
	Trashed  bool
}

// Message is a Gmail message.
type Message struct {
	ID, ThreadID, From, To, Subject, MessageID string
	Labels                                     []string
	History                                    int
	// Body is the text part; InReplyTo the Message-ID a reply answers.
	Body, InReplyTo string
	Attachments     []Attachment
}

// Attachment is a file attached to a message.
type Attachment struct {
	Filename, MimeType string
	Data               []byte
}

// Event is a Calendar event.
type Event struct {
	ID, Summary, Start, End, Status string
	Attendees                       []string
	Version                         int
	seq                             int
}

// Server is the fake.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	files    map[string]*File
	changes  []string // file ids in change order; page token = index
	sheets   map[string]map[string][][]any
	perms    map[string][]map[string]any
	messages []*Message
	labels   []map[string]any
	history  int
	events   map[string][]*Event
	evSeq    int
	channels map[string]map[string]any
	nextID   int
	effects  atomic.Int32
	fault    struct {
		sync.Mutex
		method, status, reason string
		times                  int
	}
}

// New starts the fake: a Drive folder "Invoices" (fold-1), a spreadsheet
// "Tracker" (ss-1) with an "Invoices" sheet, an inbox message, and a primary
// calendar with one event.
func New(t *testing.T) *Server {
	s := &Server{
		files: map[string]*File{}, sheets: map[string]map[string][][]any{}, perms: map[string][]map[string]any{},
		events: map[string][]*Event{}, channels: map[string]map[string]any{}, nextID: 100, history: 1000,
	}
	s.files["root"] = &File{ID: "root", Name: "My Drive", MimeType: "application/vnd.google-apps.folder"}
	s.files["fold-1"] = &File{ID: "fold-1", Name: "Invoices", MimeType: "application/vnd.google-apps.folder", Parents: []string{"root"}, Version: 1}
	s.files["ss-1"] = &File{ID: "ss-1", Name: "Tracker", MimeType: "application/vnd.google-apps.spreadsheet", Parents: []string{"root"}, Version: 1}
	s.sheets["ss-1"] = map[string][][]any{"Invoices": {
		{"Invoice", "Vendor", "Amount", "Shadway ID"},
		{"INV-1", "Acme", 100.0, ""},
		{"INV-2", "Globex", 250.5, ""},
	}}
	s.messages = []*Message{{ID: "gm-1", ThreadID: "gt-1", From: "ops@example.com", To: "pat@example.com", Subject: "Welcome", MessageID: "<w1@example.com>", Labels: []string{"INBOX"}, History: 1000}}
	s.labels = []map[string]any{{"id": "INBOX", "name": "INBOX", "type": "system"}, {"id": "Label_1", "name": "Filed", "type": "user"}}
	s.events["primary"] = []*Event{{ID: "ev1", Summary: "Standup", Start: "2026-09-02T09:00:00Z", End: "2026-09-02T09:15:00Z", Status: "confirmed", Version: 1}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Effects counts mutations.
func (s *Server) Effects() int { return int(s.effects.Load()) }

// Fail makes the next times requests with method (any when empty) answer
// status with a Google error reason.
func (s *Server) Fail(method string, status int, reason string, times int) {
	s.fault.Lock()
	defer s.fault.Unlock()
	s.fault.method, s.fault.status, s.fault.reason, s.fault.times = method, strconv.Itoa(status), reason, times
}

// AddRow appends a row to a sheet, as a person would.
func (s *Server) AddRow(spreadsheet, sheet string, values ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sheets[spreadsheet][sheet] = append(s.sheets[spreadsheet][sheet], values)
	s.files[spreadsheet].Version++
}

// AddFile creates a file, as a person uploading would.
func (s *Server) AddFile(parent, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &File{ID: s.id("file"), Name: name, MimeType: "application/pdf", Parents: []string{parent}, Version: 1}
	s.files[f.ID] = f
	s.changes = append(s.changes, f.ID)
}

// Receive delivers a message to the inbox.
func (s *Server) Receive(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history++
	s.messages = append(s.messages, &Message{ID: s.id("gm"), ThreadID: s.id("gt"), From: "vendor@example.org", To: "pat@example.com",
		Subject: subject, MessageID: fmt.Sprintf("<r%d@example.org>", s.nextID), Labels: []string{"INBOX", "UNREAD"}, History: s.history})
}

// ReceiveFile delivers a message with a body and one attachment, and
// returns the message's id.
func (s *Server) ReceiveFile(subject, body, filename, mimeType string, data []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history++
	m := &Message{ID: s.id("gm"), ThreadID: s.id("gt"), From: "vendor@example.org", To: "pat@example.com",
		Subject: subject, MessageID: fmt.Sprintf("<r%d@example.org>", s.nextID), Labels: []string{"INBOX", "UNREAD"}, History: s.history,
		Body: body, Attachments: []Attachment{{Filename: filename, MimeType: mimeType, Data: data}}}
	s.messages = append(s.messages, m)
	return m.ID
}

// AddFileContent adds a file with content to a folder and returns its id.
func (s *Server) AddFileContent(parent, name, mimeType string, content []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &File{ID: s.id("file"), Name: name, MimeType: mimeType, Parents: []string{parent}, Content: content, Version: 1, AppProps: map[string]string{}}
	s.files[f.ID] = f
	s.changes = append(s.changes, f.ID)
	return f.ID
}

// FileNamed returns a copy of the live file with this name, or nil.
func (s *Server) FileNamed(name string) *File {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		if f.Name == name && !f.Trashed {
			c := *f
			return &c
		}
	}
	return nil
}

// ReplyTo returns a copy of the newest message answering the one with
// this Message-ID, or nil.
func (s *Server) ReplyTo(messageID string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].InReplyTo == messageID {
			c := *s.messages[i]
			return &c
		}
	}
	return nil
}

// Message returns a copy of the message with this id, or nil.
func (s *Server) Message(id string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.messages {
		if m.ID == id {
			c := *m
			return &c
		}
	}
	return nil
}

// AddEvent creates an event, as a person would.
func (s *Server) AddEvent(summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evSeq++
	s.events["primary"] = append(s.events["primary"], &Event{ID: s.id("ev"), Summary: summary, Start: "2026-09-05T10:00:00Z", End: "2026-09-05T11:00:00Z", Status: "confirmed", Version: 1, seq: s.evSeq})
}

// Channels returns open push channels.
func (s *Server) Channels() map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]any, len(s.channels))
	for k, v := range s.channels {
		out[k] = v
	}
	return out
}

func (s *Server) id(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s%d", prefix, s.nextID)
}

func (s *Server) takeFault(method string) (int, string, bool) {
	s.fault.Lock()
	defer s.fault.Unlock()
	if s.fault.times == 0 || (s.fault.method != "" && s.fault.method != method) {
		return 0, "", false
	}
	s.fault.times--
	status, _ := strconv.Atoi(s.fault.status)
	return status, s.fault.reason, true
}

type route struct {
	method string
	re     *regexp.Regexp
	fn     func(s *Server, w http.ResponseWriter, r *http.Request, m []string)
}

var routes = registerRoutes()

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+Token {
		writeErr(w, 401, "authError")
		return
	}
	if status, reason, ok := s.takeFault(r.Method); ok {
		writeErr(w, status, reason)
		return
	}
	path, _ := url.PathUnescape(r.URL.EscapedPath())
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rt := range routes {
		if rt.method == r.Method {
			if m := rt.re.FindStringSubmatch(path); m != nil {
				rt.fn(s, w, r, m)
				return
			}
		}
	}
	writeErr(w, 404, "notFound")
}

func writeErr(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": status, "message": "fake failure mentioning " + Token,
		"errors": []any{map[string]any{"reason": reason}}}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decode(r *http.Request, v any) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	_ = json.Unmarshal(raw, v)
}

func fileJSON(f *File) map[string]any {
	props := map[string]any{}
	for k, v := range f.AppProps {
		props[k] = v
	}
	parents := make([]any, 0, len(f.Parents))
	for _, p := range f.Parents {
		parents = append(parents, p)
	}
	return map[string]any{
		"id": f.ID, "name": f.Name, "mimeType": f.MimeType, "parents": parents, "appProperties": props, "trashed": f.Trashed,
		"size": strconv.Itoa(len(f.Content)), "version": strconv.Itoa(f.Version), "modifiedTime": fmt.Sprintf("2026-09-01T12:%02d:00Z", f.Version%60),
		"webViewLink": "https://drive.google.com/file/d/" + f.ID + "/view",
	}
}

var (
	reAppProp = regexp.MustCompile(`appProperties has \{ key='([^']*)' and value='([^']*)' \}`)
	reParent  = regexp.MustCompile(`'([^']*)' in parents`)
	reName    = regexp.MustCompile(`name = '((?:[^'\\]|\\.)*)'`)
	reContain = regexp.MustCompile(`name contains '((?:[^'\\]|\\.)*)'`)
	reMime    = regexp.MustCompile(`mimeType = '([^']*)'`)
	reRange   = regexp.MustCompile(`^(?:'((?:[^']|'')*)'|([^!]+))(?:!(.*))?$`)
	reRowRef  = regexp.MustCompile(`^[A-Z]+(\d+)(?::[A-Z]+(\d+))?$`)
)

func (s *Server) query(q string) []*File {
	var out []*File
	ids := make([]string, 0, len(s.files))
	for id := range s.files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		f := s.files[id]
		if f.ID == "root" || (strings.Contains(q, "trashed = false") && f.Trashed) {
			continue
		}
		if m := reAppProp.FindStringSubmatch(q); m != nil && f.AppProps[m[1]] != m[2] {
			continue
		}
		if m := reParent.FindStringSubmatch(q); m != nil && !contains(f.Parents, m[1]) {
			continue
		}
		if m := reName.FindStringSubmatch(q); m != nil && f.Name != strings.ReplaceAll(m[1], `\'`, "'") {
			continue
		}
		if m := reContain.FindStringSubmatch(q); m != nil && !strings.Contains(strings.ToLower(f.Name), strings.ToLower(m[1])) {
			continue
		}
		if m := reMime.FindStringSubmatch(q); m != nil && f.MimeType != m[1] {
			continue
		}
		out = append(out, f)
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// sheetRange resolves an A1 range to a sheet name and the 1-based first and
// last rows it covers (0 when unbounded).
func sheetRange(raw string) (sheet string, first, last int) {
	m := reRange.FindStringSubmatch(raw)
	if m == nil {
		return raw, 0, 0
	}
	sheet = m[2]
	if m[1] != "" {
		sheet = strings.ReplaceAll(m[1], "''", "'")
	}
	a1 := m[3]
	switch {
	case a1 == "":
		return sheet, 0, 0
	case regexp.MustCompile(`^\d+:\d+$`).MatchString(a1):
		parts := strings.Split(a1, ":")
		first, _ = strconv.Atoi(parts[0])
		last, _ = strconv.Atoi(parts[1])
		return sheet, first, last
	}
	if rm := reRowRef.FindStringSubmatch(a1); rm != nil {
		first, _ = strconv.Atoi(rm[1])
		last = first
		if rm[2] != "" {
			last, _ = strconv.Atoi(rm[2])
		}
	}
	return sheet, first, last
}

func colLetter(n int) string {
	out := ""
	for n > 0 {
		n--
		out = string(rune('A'+n%26)) + out
		n /= 26
	}
	return out
}

func registerRoutes() []route {
	var rs []route
	handle := func(method, pattern string, fn func(s *Server, w http.ResponseWriter, r *http.Request, m []string)) {
		rs = append(rs, route{method: method, re: regexp.MustCompile("^" + pattern + "$"), fn: fn})
	}

	// Sheets.
	handle(http.MethodGet, `/v4/spreadsheets/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		book, ok := s.sheets[m[1]]
		if !ok {
			writeErr(w, 404, "NOT_FOUND")
			return
		}
		names := make([]string, 0, len(book))
		for n := range book {
			names = append(names, n)
		}
		sort.Strings(names)
		var sheets []any
		for i, n := range names {
			sheets = append(sheets, map[string]any{"properties": map[string]any{"sheetId": i, "title": n, "gridProperties": map[string]any{"rowCount": 1000, "columnCount": 26}}})
		}
		writeJSON(w, 200, map[string]any{"spreadsheetId": m[1], "properties": map[string]any{"title": s.files[m[1]].Name}, "sheets": sheets})
	})
	handle(http.MethodGet, `/v4/spreadsheets/([^/]+)/values/(.+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		sheet, first, last := sheetRange(m[2])
		rows, ok := s.sheets[m[1]][sheet]
		if !ok {
			writeErr(w, 400, "INVALID_ARGUMENT")
			return
		}
		lo, hi := 1, len(rows)
		if first > 0 {
			lo, hi = first, min(last, len(rows))
		}
		var out []any
		for i := lo; i <= hi; i++ {
			out = append(out, rows[i-1])
		}
		writeJSON(w, 200, map[string]any{"range": m[2], "majorDimension": "ROWS", "values": out})
	})
	handle(http.MethodPost, `/v4/spreadsheets/([^/]+)/values/(.+):append`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		sheet, _, _ := sheetRange(m[2])
		rows, ok := s.sheets[m[1]][sheet]
		if !ok {
			writeErr(w, 400, "INVALID_ARGUMENT")
			return
		}
		var in struct {
			Values [][]any `json:"values"`
		}
		decode(r, &in)
		if len(in.Values) != 1 {
			writeErr(w, 400, "INVALID_ARGUMENT")
			return
		}
		s.effects.Add(1)
		s.sheets[m[1]][sheet] = append(rows, in.Values[0])
		s.files[m[1]].Version++
		n := len(rows) + 1
		writeJSON(w, 200, map[string]any{"spreadsheetId": m[1], "updates": map[string]any{
			"updatedRange": fmt.Sprintf("'%s'!A%d:%s%d", strings.ReplaceAll(sheet, "'", "''"), n, colLetter(len(in.Values[0])), n), "updatedRows": 1}})
	})
	handle(http.MethodPut, `/v4/spreadsheets/([^/]+)/values/([^:]+(?::[A-Z]+\d+)?)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		sheet, first, _ := sheetRange(m[2])
		rows, ok := s.sheets[m[1]][sheet]
		if !ok || first < 2 || first > len(rows) {
			writeErr(w, 400, "INVALID_ARGUMENT")
			return
		}
		var in struct {
			Values [][]any `json:"values"`
		}
		decode(r, &in)
		s.effects.Add(1)
		rows[first-1] = in.Values[0]
		s.files[m[1]].Version++
		writeJSON(w, 200, map[string]any{"updatedRange": m[2], "updatedRows": 1})
	})

	// Drive.
	handle(http.MethodGet, `/drive/v3/about`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"user": map[string]any{"emailAddress": "pat@example.com", "displayName": "Pat"}})
	})
	handle(http.MethodGet, `/drive/v3/files`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var out []any
		for _, f := range s.query(r.URL.Query().Get("q")) {
			out = append(out, fileJSON(f))
		}
		writeJSON(w, 200, map[string]any{"files": out})
	})
	handle(http.MethodGet, `/drive/v3/files/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		f, ok := s.files[m[1]]
		if !ok {
			writeErr(w, 404, "notFound")
			return
		}
		if r.URL.Query().Get("alt") == "media" {
			// Google's own documents have no bytes to download, only exports.
			if strings.HasPrefix(f.MimeType, "application/vnd.google-apps.") {
				writeErr(w, 403, "fileNotDownloadable")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(f.Content)
			return
		}
		writeJSON(w, 200, fileJSON(f))
	})
	handle(http.MethodGet, `/drive/v3/files/([^/]+)/export`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		f, ok := s.files[m[1]]
		if !ok || r.URL.Query().Get("mimeType") != "application/pdf" {
			writeErr(w, 404, "notFound")
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF export of " + f.Name))
	})
	create := func(s *Server, w http.ResponseWriter, meta map[string]any, content []byte) {
		f := &File{ID: s.id("file"), Content: content, Version: 1, AppProps: map[string]string{}}
		f.Name, _ = meta["name"].(string)
		f.MimeType, _ = meta["mimeType"].(string)
		if parents, ok := meta["parents"].([]any); ok {
			for _, p := range parents {
				ps := fmt.Sprint(p)
				if _, ok := s.files[ps]; !ok {
					writeErr(w, 404, "notFound")
					return
				}
				f.Parents = append(f.Parents, ps)
			}
		}
		if props, ok := meta["appProperties"].(map[string]any); ok {
			for k, v := range props {
				f.AppProps[k] = fmt.Sprint(v)
			}
		}
		if f.Name == "" {
			writeErr(w, 400, "required")
			return
		}
		s.effects.Add(1)
		s.files[f.ID] = f
		s.changes = append(s.changes, f.ID)
		writeJSON(w, 200, fileJSON(f))
	}
	handle(http.MethodPost, `/drive/v3/files`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var meta map[string]any
		decode(r, &meta)
		create(s, w, meta, nil)
	})
	handle(http.MethodPost, `/upload/drive/v3/files`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || r.URL.Query().Get("uploadType") != "multipart" {
			writeErr(w, 400, "badRequest")
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		var meta map[string]any
		var content []byte
		for i := 0; ; i++ {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			raw, _ := io.ReadAll(part)
			if i == 0 {
				_ = json.Unmarshal(raw, &meta)
			} else {
				content = raw
			}
		}
		create(s, w, meta, content)
	})
	handle(http.MethodPatch, `/drive/v3/files/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		f, ok := s.files[m[1]]
		if !ok {
			writeErr(w, 404, "notFound")
			return
		}
		var in map[string]any
		decode(r, &in)
		q := r.URL.Query()
		if add := q.Get("addParents"); add != "" {
			if _, ok := s.files[add]; !ok {
				writeErr(w, 404, "notFound")
				return
			}
		}
		s.effects.Add(1)
		if name, ok := in["name"].(string); ok && name != "" {
			f.Name = name
		}
		if rm := q.Get("removeParents"); rm != "" {
			var kept []string
			for _, p := range f.Parents {
				if p != rm {
					kept = append(kept, p)
				}
			}
			f.Parents = kept
		}
		if add := q.Get("addParents"); add != "" && !contains(f.Parents, add) {
			f.Parents = append(f.Parents, add)
		}
		f.Version++
		s.changes = append(s.changes, f.ID)
		writeJSON(w, 200, fileJSON(f))
	})
	handle(http.MethodGet, `/drive/v3/files/([^/]+)/permissions`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		out := make([]any, 0, len(s.perms[m[1]]))
		for _, p := range s.perms[m[1]] {
			out = append(out, p)
		}
		writeJSON(w, 200, map[string]any{"permissions": out})
	})
	handle(http.MethodPost, `/drive/v3/files/([^/]+)/permissions`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		if _, ok := s.files[m[1]]; !ok {
			writeErr(w, 404, "notFound")
			return
		}
		var in map[string]any
		decode(r, &in)
		s.effects.Add(1)
		in["id"] = s.id("perm")
		s.perms[m[1]] = append(s.perms[m[1]], in)
		writeJSON(w, 200, in)
	})
	handle(http.MethodGet, `/drive/v3/changes/startPageToken`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"startPageToken": strconv.Itoa(len(s.changes))})
	})
	handle(http.MethodGet, `/drive/v3/changes`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		from, err := strconv.Atoi(r.URL.Query().Get("pageToken"))
		if err != nil || from > len(s.changes) {
			writeErr(w, 400, "invalid")
			return
		}
		var out []any
		for _, id := range s.changes[from:] {
			out = append(out, map[string]any{"fileId": id, "removed": false, "file": fileJSON(s.files[id])})
		}
		writeJSON(w, 200, map[string]any{"changes": out, "newStartPageToken": strconv.Itoa(len(s.changes))})
	})
	handle(http.MethodPost, `/drive/v3/changes/watch`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in map[string]any
		decode(r, &in)
		if in["token"] == "" || in["address"] == "" {
			writeErr(w, 400, "invalid")
			return
		}
		in["resourceId"] = s.id("res")
		s.channels[fmt.Sprint(in["id"])] = in
		writeJSON(w, 200, in)
	})
	handle(http.MethodPost, `/drive/v3/channels/stop`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in map[string]any
		decode(r, &in)
		if _, ok := s.channels[fmt.Sprint(in["id"])]; !ok {
			writeErr(w, 404, "notFound")
			return
		}
		delete(s.channels, fmt.Sprint(in["id"]))
		w.WriteHeader(204)
	})

	// Gmail.
	g := `/gmail/v1/users/me`
	handle(http.MethodGet, g+`/profile`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"emailAddress": "pat@example.com", "historyId": strconv.Itoa(s.history)})
	})
	handle(http.MethodGet, g+`/messages`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		q := r.URL.Query().Get("q")
		label := r.URL.Query().Get("labelIds")
		var out []any
		for i := len(s.messages) - 1; i >= 0; i-- {
			m := s.messages[i]
			if strings.HasPrefix(q, "rfc822msgid:") && strings.Trim(strings.TrimPrefix(q, "rfc822msgid:"), "<>") != strings.Trim(m.MessageID, "<>") {
				continue
			}
			if label != "" && !contains(m.Labels, label) {
				continue
			}
			out = append(out, map[string]any{"id": m.ID, "threadId": m.ThreadID})
		}
		writeJSON(w, 200, map[string]any{"messages": out, "resultSizeEstimate": len(out)})
	})
	handle(http.MethodGet, g+`/messages/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		for _, msg := range s.messages {
			if msg.ID == m[1] {
				out := messageJSON(msg)
				if r.URL.Query().Get("format") == "full" {
					out["payload"] = fullPayload(msg, s.attachmentSeq())
				}
				writeJSON(w, 200, out)
				return
			}
		}
		writeErr(w, 404, "notFound")
	})
	// Gmail mints a new attachment id on every read of a message; the fake
	// does too, and answers any id it minted for that message's files.
	handle(http.MethodGet, g+`/messages/([^/]+)/attachments/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, msg := range s.messages {
			if msg.ID != m[1] {
				continue
			}
			for i, a := range msg.Attachments {
				if strings.HasSuffix(m[2], fmt.Sprintf("-%d", i)) {
					writeJSON(w, 200, map[string]any{"size": len(a.Data), "data": base64.URLEncoding.EncodeToString(a.Data)})
					return
				}
			}
		}
		writeErr(w, 404, "notFound")
	})
	handle(http.MethodGet, g+`/threads/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		var out []any
		for _, msg := range s.messages {
			if msg.ThreadID == m[1] {
				out = append(out, messageJSON(msg))
			}
		}
		if len(out) == 0 {
			writeErr(w, 404, "notFound")
			return
		}
		writeJSON(w, 200, map[string]any{"id": m[1], "messages": out})
	})
	handle(http.MethodPost, g+`/messages/send`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in struct {
			Raw      string `json:"raw"`
			ThreadID string `json:"threadId"`
		}
		decode(r, &in)
		raw, err := base64.URLEncoding.DecodeString(in.Raw)
		if err != nil {
			raw, err = base64.RawURLEncoding.DecodeString(in.Raw)
		}
		if err != nil {
			writeErr(w, 400, "invalidArgument")
			return
		}
		parsed, err := mail.ReadMessage(bufio.NewReader(strings.NewReader(string(raw))))
		if err != nil || parsed.Header.Get("To") == "" {
			writeErr(w, 400, "invalidArgument")
			return
		}
		body, files, err := readMIME(parsed)
		if err != nil {
			writeErr(w, 400, "invalidArgument")
			return
		}
		s.effects.Add(1)
		s.history++
		thread := in.ThreadID
		if thread == "" {
			thread = s.id("gt")
		}
		subject, _ := new(mime.WordDecoder).DecodeHeader(parsed.Header.Get("Subject"))
		msg := &Message{ID: s.id("gm"), ThreadID: thread, From: "pat@example.com", To: parsed.Header.Get("To"),
			Subject: subject, MessageID: parsed.Header.Get("Message-ID"), Labels: []string{"SENT"}, History: s.history,
			Body: body, InReplyTo: parsed.Header.Get("In-Reply-To"), Attachments: files}
		s.messages = append(s.messages, msg)
		writeJSON(w, 200, map[string]any{"id": msg.ID, "threadId": msg.ThreadID, "labelIds": msg.Labels})
	})
	handle(http.MethodPost, g+`/messages/([^/]+)/modify`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Add    []string `json:"addLabelIds"`
			Remove []string `json:"removeLabelIds"`
		}
		decode(r, &in)
		for _, msg := range s.messages {
			if msg.ID != m[1] {
				continue
			}
			for _, l := range append(append([]string(nil), in.Add...), in.Remove...) {
				known := false
				for _, lab := range s.labels {
					known = known || lab["id"] == l
				}
				if !known && l != "UNREAD" && l != "STARRED" {
					writeErr(w, 400, "invalidArgument")
					return
				}
			}
			s.effects.Add(1)
			var kept []string
			for _, l := range msg.Labels {
				if !contains(in.Remove, l) {
					kept = append(kept, l)
				}
			}
			for _, l := range in.Add {
				if !contains(kept, l) {
					kept = append(kept, l)
				}
			}
			msg.Labels = kept
			writeJSON(w, 200, messageJSON(msg))
			return
		}
		writeErr(w, 404, "notFound")
	})
	handle(http.MethodGet, g+`/labels`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		out := make([]any, 0, len(s.labels))
		for _, l := range s.labels {
			out = append(out, l)
		}
		writeJSON(w, 200, map[string]any{"labels": out})
	})
	handle(http.MethodPost, g+`/labels`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in map[string]any
		decode(r, &in)
		for _, l := range s.labels {
			if strings.EqualFold(fmt.Sprint(l["name"]), fmt.Sprint(in["name"])) {
				writeErr(w, 409, "duplicate")
				return
			}
		}
		s.effects.Add(1)
		l := map[string]any{"id": s.id("Label_"), "name": in["name"], "type": "user"}
		s.labels = append(s.labels, l)
		writeJSON(w, 200, l)
	})
	handle(http.MethodGet, g+`/history`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		start, _ := strconv.Atoi(r.URL.Query().Get("startHistoryId"))
		if start < 1000 {
			writeErr(w, 404, "notFound")
			return
		}
		var out []any
		for _, m := range s.messages {
			if m.History > start && contains(m.Labels, "INBOX") {
				out = append(out, map[string]any{"id": strconv.Itoa(m.History), "messagesAdded": []any{map[string]any{"message": map[string]any{"id": m.ID, "threadId": m.ThreadID, "labelIds": m.Labels}}}})
			}
		}
		writeJSON(w, 200, map[string]any{"history": out, "historyId": strconv.Itoa(s.history)})
	})

	// Calendar.
	c := `/calendar/v3`
	handle(http.MethodGet, c+`/users/me/calendarList`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": "primary", "summary": "pat@example.com", "accessRole": "owner", "primary": true}}})
	})
	handle(http.MethodGet, c+`/calendars/([^/]+)/events`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		evs, ok := s.events[m[1]]
		if !ok {
			writeErr(w, 404, "notFound")
			return
		}
		since := -1
		if tok := r.URL.Query().Get("syncToken"); tok != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(tok, "sync-"))
			if err != nil {
				writeErr(w, 410, "fullSyncRequired")
				return
			}
			since = n
		}
		var out []any
		for _, e := range evs {
			if since < 0 || e.seq > since {
				out = append(out, eventJSON(e))
			}
		}
		writeJSON(w, 200, map[string]any{"items": out, "nextSyncToken": fmt.Sprintf("sync-%d", s.evSeq)})
	})
	handle(http.MethodPost, c+`/calendars/([^/]+)/events`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
			Start   struct {
				DateTime string `json:"dateTime"`
			} `json:"start"`
			End struct {
				DateTime string `json:"dateTime"`
			} `json:"end"`
			Attendees []struct {
				Email string `json:"email"`
			} `json:"attendees"`
		}
		decode(r, &in)
		for _, e := range s.events[m[1]] {
			if in.ID != "" && e.ID == in.ID {
				writeErr(w, 409, "duplicate")
				return
			}
		}
		if in.Start.DateTime == "" || in.End.DateTime == "" {
			writeErr(w, 400, "required")
			return
		}
		s.effects.Add(1)
		s.evSeq++
		e := &Event{ID: in.ID, Summary: in.Summary, Start: in.Start.DateTime, End: in.End.DateTime, Status: "confirmed", Version: 1, seq: s.evSeq}
		if e.ID == "" {
			e.ID = s.id("ev")
		}
		for _, a := range in.Attendees {
			e.Attendees = append(e.Attendees, a.Email)
		}
		s.events[m[1]] = append(s.events[m[1]], e)
		writeJSON(w, 200, eventJSON(e))
	})
	handle(http.MethodGet, c+`/calendars/([^/]+)/events/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, e := range s.events[m[1]] {
			if e.ID == m[2] {
				writeJSON(w, 200, eventJSON(e))
				return
			}
		}
		writeErr(w, 404, "notFound")
	})
	handle(http.MethodPatch, c+`/calendars/([^/]+)/events/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Summary *string `json:"summary"`
			Start   *struct {
				DateTime string `json:"dateTime"`
			} `json:"start"`
			End *struct {
				DateTime string `json:"dateTime"`
			} `json:"end"`
		}
		decode(r, &in)
		for _, e := range s.events[m[1]] {
			if e.ID != m[2] {
				continue
			}
			s.effects.Add(1)
			s.evSeq++
			e.seq = s.evSeq
			e.Version++
			if in.Summary != nil {
				e.Summary = *in.Summary
			}
			if in.Start != nil {
				e.Start = in.Start.DateTime
			}
			if in.End != nil {
				e.End = in.End.DateTime
			}
			writeJSON(w, 200, eventJSON(e))
			return
		}
		writeErr(w, 404, "notFound")
	})
	handle(http.MethodPost, c+`/freeBusy`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		decode(r, &in)
		cals := map[string]any{}
		for _, it := range in.Items {
			cals[it.ID] = map[string]any{"busy": []any{map[string]any{"start": "2026-09-02T09:00:00Z", "end": "2026-09-02T09:15:00Z"}}}
		}
		writeJSON(w, 200, map[string]any{"calendars": cals})
	})
	return rs
}

// attachmentSeq is a fresh prefix for the attachment ids one read mints.
func (s *Server) attachmentSeq() string {
	s.nextID++
	return fmt.Sprintf("att%d", s.nextID)
}

// fullPayload is a message in Gmail's full format: a text part and one part
// per attachment, the first inline and the rest by attachment id, as Gmail
// does for small and large files.
func fullPayload(m *Message, seq string) map[string]any {
	headers := messageJSON(m)["payload"].(map[string]any)["headers"]
	parts := []any{map[string]any{"mimeType": "text/plain", "filename": "", "body": map[string]any{
		"size": len(m.Body), "data": base64.URLEncoding.EncodeToString([]byte(m.Body))}}}
	for i, a := range m.Attachments {
		body := map[string]any{"size": len(a.Data)}
		if i == 0 && len(a.Data) < 64 {
			body["data"] = base64.URLEncoding.EncodeToString(a.Data)
		} else {
			body["attachmentId"] = fmt.Sprintf("%s-%d", seq, i)
		}
		parts = append(parts, map[string]any{"mimeType": a.MimeType, "filename": a.Filename, "body": body})
	}
	return map[string]any{"mimeType": "multipart/mixed", "headers": headers, "body": map[string]any{"size": 0}, "parts": parts}
}

// readMIME reads a sent message's text and attached files.
func readMIME(msg *mail.Message) (string, []Attachment, error) {
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		return "", nil, err
	}
	decode := func(r io.Reader, enc string) ([]byte, error) {
		raw, err := io.ReadAll(r)
		if err != nil || !strings.EqualFold(enc, "base64") {
			return raw, err
		}
		return base64.StdEncoding.DecodeString(strings.NewReplacer("\r", "", "\n", "").Replace(string(raw)))
	}
	if !strings.HasPrefix(mediaType, "multipart/") {
		body, err := decode(msg.Body, msg.Header.Get("Content-Transfer-Encoding"))
		return string(body), nil, err
	}
	var text string
	var files []Attachment
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			return text, files, nil
		}
		if err != nil {
			return "", nil, err
		}
		data, err := decode(p, p.Header.Get("Content-Transfer-Encoding"))
		if err != nil {
			return "", nil, err
		}
		if name := p.FileName(); name != "" {
			t, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
			files = append(files, Attachment{Filename: name, MimeType: t, Data: data})
			continue
		}
		text = string(data)
	}
}

func messageJSON(m *Message) map[string]any {
	labels := make([]any, 0, len(m.Labels))
	for _, l := range m.Labels {
		labels = append(labels, l)
	}
	return map[string]any{
		"id": m.ID, "threadId": m.ThreadID, "labelIds": labels, "snippet": m.Subject, "historyId": strconv.Itoa(m.History),
		"internalDate": "1788264000000",
		"payload": map[string]any{"headers": []any{
			map[string]any{"name": "From", "value": m.From}, map[string]any{"name": "To", "value": m.To},
			map[string]any{"name": "Subject", "value": m.Subject}, map[string]any{"name": "Message-ID", "value": m.MessageID},
		}},
	}
}

func eventJSON(e *Event) map[string]any {
	att := make([]any, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		att = append(att, map[string]any{"email": a})
	}
	return map[string]any{
		"id": e.ID, "summary": e.Summary, "status": e.Status, "etag": fmt.Sprintf(`"%s-%d"`, e.ID, e.Version),
		"start": map[string]any{"dateTime": e.Start}, "end": map[string]any{"dateTime": e.End}, "attendees": att,
		"htmlLink": "https://calendar.google.com/event?eid=" + e.ID,
	}
}
