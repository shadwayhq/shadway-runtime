// Package graphtest is an in-memory Microsoft Graph for connector tests: an
// httptest server that answers the Excel, drive, mail, calendar and
// subscription endpoints the Microsoft connectors use, with response shapes
// recorded from Graph v1.0. It counts effects (mutations that change what a
// person would see) so the conformance suite can prove one dispatch per
// idempotency key, and it can inject one failure for the next request.
//
// Like providertest, it is a non-test package imported only from tests.
package graphtest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Token is the access token the fake accepts.
const Token = "graph-fake-access-token-7c1e"

// Item is a drive item.
type Item struct {
	ID       string
	Name     string
	ParentID string
	Folder   bool
	Content  []byte
	ETag     int
	Modified time.Time
	Deleted  bool
}

// Table is an Excel table.
type Table struct {
	ID      string
	Name    string
	Columns []string
	Rows    [][]any
}

// Message is a mail message.
type Message struct {
	ID               string
	InternetID       string
	Folder           string
	Subject          string
	Body             string
	To               []string
	From             string
	IsDraft          bool
	IsRead           bool
	Categories       []string
	Marker           string
	ReceivedDateTime time.Time
	seq              int
	// ConversationID groups a message with its replies; ReplyTo is the id
	// of the message a reply answers.
	ConversationID string
	ReplyTo        string
	Attachments    []Attachment
}

// Attachment is a file attached to a message.
type Attachment struct {
	Name, ContentType string
	Data              []byte
}

// upload is an attachment upload session in progress.
type upload struct {
	message, name, contentType string
	size                       int
	data                       []byte
}

// Event is a calendar event.
type Event struct {
	ID            string
	CalendarID    string
	Subject       string
	Start, End    string
	TransactionID string
	Attendees     []string
	seq           int
}

// Server is the fake.
type Server struct {
	*httptest.Server

	mu       sync.Mutex
	drives   map[string]map[string]*Item // drive → item id → item
	roots    map[string]string
	tables   map[string][]*Table // workbook item id → tables
	messages []*Message
	events   []*Event
	subs     map[string]map[string]any
	perms    map[string][]map[string]any
	seq      int
	itemSeq  map[string]int // item id → change seq
	nextID   int
	effects  atomic.Int32
	fault    fault
	now      time.Time
	uploads  map[string]*upload
}

// New starts the fake with one drive ("drive-1") holding a workbook
// ("book-1", Invoices.xlsx) with an Invoices table, and an Inbox.
func New(t *testing.T) *Server {
	s := &Server{
		drives: map[string]map[string]*Item{}, roots: map[string]string{}, tables: map[string][]*Table{},
		subs: map[string]map[string]any{}, perms: map[string][]map[string]any{}, itemSeq: map[string]int{}, uploads: map[string]*upload{},
		now: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC),
		// Generated ids start past the seeded ones.
		nextID: 100,
	}
	s.drives["drive-1"] = map[string]*Item{}
	s.roots["drive-1"] = "root-1"
	s.drives["drive-1"]["root-1"] = &Item{ID: "root-1", Name: "root", Folder: true}
	s.drives["drive-1"]["folder-1"] = &Item{ID: "folder-1", Name: "Invoices", ParentID: "root-1", Folder: true}
	s.drives["drive-1"]["book-1"] = &Item{ID: "book-1", Name: "Invoices.xlsx", ParentID: "root-1", Content: []byte("xlsx")}
	s.tables["book-1"] = []*Table{{ID: "{T1}", Name: "Invoices", Columns: []string{"Invoice", "Vendor", "Amount", "Shadway ID"},
		Rows: [][]any{{"INV-1", "Acme", 100.0, ""}, {"INV-2", "Globex", 250.5, ""}}}}
	s.messages = []*Message{{ID: "msg-1", InternetID: "<m1@contoso>", Folder: "inbox", Subject: "Welcome", From: "ops@contoso.com", ReceivedDateTime: s.now.Add(-time.Hour)}}
	s.events = []*Event{{ID: "evt-1", CalendarID: "cal-1", Subject: "Standup", Start: "2026-09-02T09:00:00", End: "2026-09-02T09:15:00"}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// BaseURL is the Graph base for connectors.
func (s *Server) BaseURL() string { return s.URL + "/v1.0" }

// Effects counts mutations.
func (s *Server) Effects() int { return int(s.effects.Load()) }

type fault struct {
	mu     sync.Mutex
	method string
	status int
	code   string
	times  int
}

// Fail makes the next times requests with method (any method when empty)
// answer status with a Graph error code.
func (s *Server) Fail(method string, status int, code string, times int) {
	s.fault.mu.Lock()
	defer s.fault.mu.Unlock()
	s.fault.method, s.fault.status, s.fault.code, s.fault.times = method, status, code, times
}

func (s *Server) takeFault(method string) (int, string, bool) {
	s.fault.mu.Lock()
	defer s.fault.mu.Unlock()
	if s.fault.times == 0 || (s.fault.method != "" && s.fault.method != method) {
		return 0, "", false
	}
	s.fault.times--
	return s.fault.status, s.fault.code, true
}

// AddInboxMessage delivers a message to the inbox, as a sender would.
func (s *Server) AddInboxMessage(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.seq++
	s.messages = append(s.messages, &Message{ID: fmt.Sprintf("msg-in-%d", s.nextID), InternetID: fmt.Sprintf("<in%d@contoso>", s.nextID),
		Folder: "inbox", Subject: subject, From: "vendor@fabrikam.com", ReceivedDateTime: s.now.Add(time.Duration(s.nextID) * time.Minute), seq: s.seq})
}

// AddInboxFile delivers a message with a body and one attached file, and
// returns its id.
func (s *Server) AddInboxFile(subject, body, name, contentType string, data []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.seq++
	m := &Message{ID: fmt.Sprintf("msg-in-%d", s.nextID), InternetID: fmt.Sprintf("<in%d@contoso>", s.nextID), ConversationID: fmt.Sprintf("conv-%d", s.nextID),
		Folder: "inbox", Subject: subject, Body: body, From: "vendor@fabrikam.com", ReceivedDateTime: s.now.Add(time.Duration(s.nextID) * time.Minute), seq: s.seq,
		Attachments: []Attachment{{Name: name, ContentType: contentType, Data: data}}}
	s.messages = append(s.messages, m)
	return m.ID
}

// Message returns a copy of the message with this id (or, once sent, the
// id it was sent under), or nil.
func (s *Server) Message(id string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.messages {
		if m.ID == id || m.ID == "sent-"+id {
			c := *m
			return &c
		}
	}
	return nil
}

// ReplyTo returns a copy of the newest reply to the message with this id,
// or nil.
func (s *Server) ReplyTo(id string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.messages) - 1; i >= 0; i-- {
		if s.messages[i].ReplyTo == id {
			c := *s.messages[i]
			return &c
		}
	}
	return nil
}

// AddRow appends a row to a table, as a person editing the workbook would.
func (s *Server) AddRow(workbook, table string, values ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.table(workbook, table); t != nil {
		t.Rows = append(t.Rows, values)
	}
}

// AddFile creates a file in a drive folder, as a person uploading would.
func (s *Server) AddFile(drive, parent, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("item-ext-%d", s.nextID)
	s.drives[drive][id] = &Item{ID: id, Name: name, ParentID: parent, Content: []byte(name)}
	s.touch(id)
}

// AddEvent creates an event, as a person would.
func (s *Server) AddEvent(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.seq++
	s.events = append(s.events, &Event{ID: fmt.Sprintf("evt-ext-%d", s.nextID), CalendarID: "cal-1", Subject: subject, Start: "2026-09-03T10:00:00", End: "2026-09-03T11:00:00", seq: s.seq})
}

// Subscriptions returns the live subscriptions.
func (s *Server) Subscriptions() map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]any, len(s.subs))
	for k, v := range s.subs {
		out[k] = v
	}
	return out
}

func (s *Server) touch(id string) {
	s.seq++
	s.itemSeq[id] = s.seq
	for _, d := range s.drives {
		if it, ok := d[id]; ok {
			it.ETag++
		}
	}
}

func (s *Server) table(workbook, table string) *Table {
	for _, t := range s.tables[workbook] {
		if t.ID == table || t.Name == table {
			return t
		}
	}
	return nil
}

type route struct {
	method string
	re     *regexp.Regexp
	fn     func(s *Server, w http.ResponseWriter, r *http.Request, m []string)
}

var routes = registerRoutes()

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	// Upload session URLs are signed for one upload and take no token;
	// Graph refuses one sent with it, so the fake does too.
	if strings.HasPrefix(r.URL.Path, "/upload/") {
		s.serveUpload(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+Token {
		writeErr(w, http.StatusUnauthorized, "InvalidAuthenticationToken")
		return
	}
	if status, code, ok := s.takeFault(r.Method); ok {
		writeErr(w, status, code)
		return
	}
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/v1.0")
	path, _ = url.PathUnescape(path)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rt := range routes {
		if rt.method != r.Method {
			continue
		}
		if m := rt.re.FindStringSubmatch(path); m != nil {
			rt.fn(s, w, r, m)
			return
		}
	}
	writeErr(w, http.StatusNotFound, "itemNotFound")
}

func (s *Server) serveUpload(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		writeErr(w, http.StatusUnauthorized, "InvalidAuthenticationToken")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[strings.TrimPrefix(r.URL.Path, "/upload/")]
	if !ok || r.Method != http.MethodPut {
		writeErr(w, http.StatusNotFound, "itemNotFound")
		return
	}
	var start, end, total int
	if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil || start != len(u.data) || total != u.size {
		writeErr(w, http.StatusBadRequest, "invalidRange")
		return
	}
	chunk, _ := io.ReadAll(r.Body)
	u.data = append(u.data, chunk...)
	if len(u.data) < u.size {
		writeJSON(w, http.StatusAccepted, map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(u.data))}})
		return
	}
	for _, m := range s.messages {
		if m.ID == u.message {
			m.Attachments = append(m.Attachments, Attachment{Name: u.name, ContentType: u.contentType, Data: u.data})
		}
	}
	delete(s.uploads, strings.TrimPrefix(r.URL.Path, "/upload/"))
	w.WriteHeader(http.StatusCreated)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Graph's messages sometimes echo request details; the connectors must
	// never surface them, so the fake includes the token to prove it.
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": "fake failure mentioning " + Token}})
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

func (s *Server) id(prefix string) string {
	s.nextID++
	return fmt.Sprintf("%s-%d", prefix, s.nextID)
}

func itemJSON(drive string, it *Item) map[string]any {
	out := map[string]any{
		"id": it.ID, "name": it.Name, "eTag": fmt.Sprintf(`"{%s},%d"`, it.ID, it.ETag), "cTag": fmt.Sprintf(`"c:{%s},%d"`, it.ID, it.ETag),
		"webUrl": "https://contoso.sharepoint.com/" + it.Name, "size": len(it.Content),
		"parentReference":      map[string]any{"driveId": drive, "id": it.ParentID},
		"lastModifiedDateTime": "2026-09-01T12:00:00Z",
	}
	if it.Folder {
		out["folder"] = map[string]any{"childCount": 0}
	} else {
		out["file"] = map[string]any{"mimeType": "application/octet-stream"}
	}
	if it.Deleted {
		out["deleted"] = map[string]any{"state": "deleted"}
	}
	return out
}

func (s *Server) byPath(drive, path string) *Item {
	parent := s.roots[drive]
	var cur *Item
	for _, part := range strings.Split(strings.Trim(path, "/"), "/") {
		cur = nil
		for _, it := range s.drives[drive] {
			if it.ParentID == parent && strings.EqualFold(it.Name, part) && !it.Deleted {
				cur = it
				break
			}
		}
		if cur == nil {
			return nil
		}
		parent = cur.ID
	}
	return cur
}

func registerRoutes() []route {
	var rs []route
	handle := func(method, pattern string, fn func(s *Server, w http.ResponseWriter, r *http.Request, m []string)) {
		rs = append(rs, route{method: method, re: regexp.MustCompile("^" + pattern + "$"), fn: fn})
	}
	handle(http.MethodGet, `/me`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"displayName": "Pat Doe", "mail": "pat@contoso.com", "userPrincipalName": "pat@contoso.com"})
	})
	handle(http.MethodGet, `/sites`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"id": "site-1", "displayName": "Projects", "webUrl": "https://contoso.sharepoint.com/sites/projects"}}})
	})
	handle(http.MethodGet, `/(?:me|sites/[^/]+)/drives`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"id": "drive-1", "name": "Documents", "driveType": "business"}}})
	})
	handle(http.MethodGet, `/me/drive`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"id": "drive-1", "name": "OneDrive", "driveType": "business"})
	})
	handle(http.MethodGet, `/drives/([^/]+)/root/search\(q='(.*)'\)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		var out []any
		ids := sortedIDs(s.drives[m[1]])
		for _, id := range ids {
			it := s.drives[m[1]][id]
			if !it.Deleted && it.ID != s.roots[m[1]] && strings.Contains(strings.ToLower(it.Name), strings.ToLower(m[2])) {
				out = append(out, itemJSON(m[1], it))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodGet, `/drives/([^/]+)/root/delta`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		token := r.URL.Query().Get("token")
		if token == "latest" {
			writeJSON(w, 200, map[string]any{"value": []any{}, "@odata.deltaLink": fmt.Sprintf("%s/v1.0/drives/%s/root/delta?token=%d", s.URL, m[1], s.seq)})
			return
		}
		since, _ := strconv.Atoi(token)
		var out []any
		for _, id := range sortedIDs(s.drives[m[1]]) {
			if s.itemSeq[id] > since {
				out = append(out, itemJSON(m[1], s.drives[m[1]][id]))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out, "@odata.deltaLink": fmt.Sprintf("%s/v1.0/drives/%s/root/delta?token=%d", s.URL, m[1], s.seq)})
	})
	handle(http.MethodGet, `/drives/([^/]+)/root:/(.+):`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		if it := s.byPath(m[1], m[2]); it != nil {
			writeJSON(w, 200, itemJSON(m[1], it))
			return
		}
		writeErr(w, 404, "itemNotFound")
	})
	handle(http.MethodGet, `/drives/([^/]+)/items/([^/:]+):/([^:]+):`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, id := range sortedIDs(s.drives[m[1]]) {
			if it := s.drives[m[1]][id]; it.ParentID == m[2] && strings.EqualFold(it.Name, m[3]) && !it.Deleted {
				writeJSON(w, 200, itemJSON(m[1], it))
				return
			}
		}
		writeErr(w, 404, "itemNotFound")
	})
	handle(http.MethodGet, `/drives/([^/]+)/items/([^/:]+)/content`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		it, ok := s.drives[m[1]][m[2]]
		if !ok || it.Folder {
			writeErr(w, 404, "itemNotFound")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(it.Content)
	})
	handle(http.MethodGet, `/drives/([^/]+)/(?:root|items/([^/:]+))/children`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		parent := m[2]
		if parent == "" {
			parent = s.roots[m[1]]
		}
		var out []any
		for _, id := range sortedIDs(s.drives[m[1]]) {
			if it := s.drives[m[1]][id]; it.ParentID == parent && !it.Deleted {
				out = append(out, itemJSON(m[1], it))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodGet, `/drives/([^/]+)/(?:root|items/([^/:]+))`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		id := m[2]
		if id == "" {
			id = s.roots[m[1]]
		}
		it, ok := s.drives[m[1]][id]
		if !ok || it.Deleted {
			writeErr(w, 404, "itemNotFound")
			return
		}
		writeJSON(w, 200, itemJSON(m[1], it))
	})
	handle(http.MethodPut, `/drives/([^/]+)/items/([^/:]+):/([^:]+):/content`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		content, _ := io.ReadAll(r.Body)
		for _, it := range s.drives[m[1]] {
			if it.ParentID == m[2] && strings.EqualFold(it.Name, m[3]) && !it.Deleted {
				if r.URL.Query().Get("@microsoft.graph.conflictBehavior") != "replace" {
					writeErr(w, 409, "nameAlreadyExists")
					return
				}
				s.effects.Add(1)
				it.Content = content
				s.touch(it.ID)
				writeJSON(w, 200, itemJSON(m[1], it))
				return
			}
		}
		if _, ok := s.drives[m[1]][m[2]]; !ok {
			writeErr(w, 404, "itemNotFound")
			return
		}
		s.effects.Add(1)
		it := &Item{ID: s.id("item"), Name: m[3], ParentID: m[2], Content: content}
		s.drives[m[1]][it.ID] = it
		s.touch(it.ID)
		writeJSON(w, 201, itemJSON(m[1], it))
	})
	handle(http.MethodPost, `/drives/([^/]+)/(?:root|items/([^/:]+))/children`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		parent := m[2]
		if parent == "" {
			parent = s.roots[m[1]]
		}
		var in map[string]any
		decode(r, &in)
		name, _ := in["name"].(string)
		for _, it := range s.drives[m[1]] {
			if it.ParentID == parent && strings.EqualFold(it.Name, name) && !it.Deleted {
				writeErr(w, 409, "nameAlreadyExists")
				return
			}
		}
		s.effects.Add(1)
		it := &Item{ID: s.id("folder"), Name: name, ParentID: parent, Folder: true}
		s.drives[m[1]][it.ID] = it
		s.touch(it.ID)
		writeJSON(w, 201, itemJSON(m[1], it))
	})
	handle(http.MethodPatch, `/drives/([^/]+)/items/([^/:]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		it, ok := s.drives[m[1]][m[2]]
		if !ok {
			writeErr(w, 404, "itemNotFound")
			return
		}
		var in struct {
			Name   string `json:"name"`
			Parent struct {
				ID string `json:"id"`
			} `json:"parentReference"`
		}
		decode(r, &in)
		if in.Parent.ID != "" {
			if _, ok := s.drives[m[1]][in.Parent.ID]; !ok {
				writeErr(w, 400, "invalidRequest")
				return
			}
		}
		s.effects.Add(1)
		if in.Name != "" {
			it.Name = in.Name
		}
		if in.Parent.ID != "" {
			it.ParentID = in.Parent.ID
		}
		s.touch(it.ID)
		writeJSON(w, 200, itemJSON(m[1], it))
	})
	handle(http.MethodPost, `/drives/([^/]+)/items/([^/:]+)/createLink`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in map[string]string
		decode(r, &in)
		for _, p := range s.perms[m[2]] {
			link, _ := p["link"].(map[string]any)
			if link["type"] == in["type"] && link["scope"] == in["scope"] {
				writeJSON(w, 200, p)
				return
			}
		}
		s.effects.Add(1)
		p := map[string]any{"id": s.id("perm"), "link": map[string]any{"type": in["type"], "scope": in["scope"], "webUrl": "https://contoso.sharepoint.com/:x:/s/" + m[2] + "/" + in["type"]}}
		s.perms[m[2]] = append(s.perms[m[2]], p)
		writeJSON(w, 201, p)
	})
	handle(http.MethodGet, `/drives/([^/]+)/items/([^/:]+)/permissions`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		out := make([]any, 0, len(s.perms[m[2]]))
		for _, p := range s.perms[m[2]] {
			out = append(out, p)
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})

	// Excel.
	wb := `/drives/([^/]+)/items/([^/]+)/workbook`
	handle(http.MethodGet, wb+`/tables`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		var out []any
		for _, t := range s.tables[m[2]] {
			out = append(out, map[string]any{"id": t.ID, "name": t.Name})
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodGet, wb+`/tables/([^/]+)/columns`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		t := s.table(m[2], m[3])
		if t == nil {
			writeErr(w, 404, "ItemNotFound")
			return
		}
		var out []any
		for i, c := range t.Columns {
			out = append(out, map[string]any{"id": strconv.Itoa(i + 1), "name": c, "index": i})
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodGet, wb+`/tables/([^/]+)/rows`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		t := s.table(m[2], m[3])
		if t == nil {
			writeErr(w, 404, "ItemNotFound")
			return
		}
		top, _ := strconv.Atoi(r.URL.Query().Get("$top"))
		skip, _ := strconv.Atoi(r.URL.Query().Get("$skip"))
		if top == 0 {
			top = 1000
		}
		var out []any
		for i := skip; i < len(t.Rows) && i < skip+top; i++ {
			out = append(out, map[string]any{"index": i, "values": []any{t.Rows[i]}})
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodPost, wb+`/tables/([^/]+)/rows(?:/add)?`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		t := s.table(m[2], m[3])
		if t == nil {
			writeErr(w, 404, "ItemNotFound")
			return
		}
		var in struct {
			Values [][]any `json:"values"`
		}
		decode(r, &in)
		if len(in.Values) != 1 || len(in.Values[0]) != len(t.Columns) {
			writeErr(w, 400, "InvalidArgument")
			return
		}
		s.effects.Add(1)
		t.Rows = append(t.Rows, in.Values[0])
		writeJSON(w, 201, map[string]any{"index": len(t.Rows) - 1, "values": in.Values})
	})
	handle(http.MethodGet, wb+`/tables/([^/]+)/rows/itemAt\(index=(\d+)\)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		t := s.table(m[2], m[3])
		i, _ := strconv.Atoi(m[4])
		if t == nil || i >= len(t.Rows) {
			writeErr(w, 404, "ItemNotFound")
			return
		}
		writeJSON(w, 200, map[string]any{"index": i, "values": []any{t.Rows[i]}})
	})
	handle(http.MethodPatch, wb+`/tables/([^/]+)/rows/itemAt\(index=(\d+)\)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		t := s.table(m[2], m[3])
		i, _ := strconv.Atoi(m[4])
		if t == nil || i >= len(t.Rows) {
			writeErr(w, 404, "ItemNotFound")
			return
		}
		var in struct {
			Values [][]any `json:"values"`
		}
		decode(r, &in)
		if len(in.Values) != 1 || len(in.Values[0]) != len(t.Columns) {
			writeErr(w, 400, "InvalidArgument")
			return
		}
		s.effects.Add(1)
		t.Rows[i] = in.Values[0]
		writeJSON(w, 200, map[string]any{"index": i, "values": in.Values})
	})

	// Mail.
	handle(http.MethodPost, `/me/messages`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in struct {
			Subject string `json:"subject"`
			Body    struct {
				Content string `json:"content"`
			} `json:"body"`
			To []struct {
				Email struct {
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"toRecipients"`
			Props []struct {
				ID    string `json:"id"`
				Value string `json:"value"`
			} `json:"singleValueExtendedProperties"`
		}
		decode(r, &in)
		msg := &Message{ID: s.id("draft"), Folder: "drafts", Subject: in.Subject, Body: in.Body.Content, IsDraft: true, From: "pat@contoso.com"}
		msg.InternetID = "<" + msg.ID + "@contoso>"
		for _, t := range in.To {
			msg.To = append(msg.To, t.Email.Address)
		}
		for _, p := range in.Props {
			msg.Marker = p.Value
		}
		if len(msg.To) == 0 {
			writeErr(w, 400, "ErrorInvalidRecipients")
			return
		}
		s.messages = append(s.messages, msg)
		writeJSON(w, 201, messageJSON(msg))
	})
	handle(http.MethodPost, `/me/messages/([^/]+)/createReply`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Message struct {
				Subject string `json:"subject"`
				Body    struct {
					Content string `json:"content"`
				} `json:"body"`
				To []struct {
					Email struct {
						Address string `json:"address"`
					} `json:"emailAddress"`
				} `json:"toRecipients"`
				Props []struct {
					Value string `json:"value"`
				} `json:"singleValueExtendedProperties"`
			} `json:"message"`
		}
		decode(r, &in)
		var orig *Message
		for _, msg := range s.messages {
			if msg.ID == m[1] {
				orig = msg
			}
		}
		if orig == nil {
			writeErr(w, 404, "ErrorItemNotFound")
			return
		}
		msg := &Message{ID: s.id("draft"), Folder: "drafts", IsDraft: true, From: "pat@contoso.com", ConversationID: orig.ConversationID,
			ReplyTo: orig.ID, Subject: "RE: " + orig.Subject, Body: in.Message.Body.Content, To: []string{orig.From}}
		msg.InternetID = "<" + msg.ID + "@contoso>"
		if in.Message.Subject != "" {
			msg.Subject = in.Message.Subject
		}
		if len(in.Message.To) > 0 {
			msg.To = nil
			for _, t := range in.Message.To {
				msg.To = append(msg.To, t.Email.Address)
			}
		}
		for _, p := range in.Message.Props {
			msg.Marker = p.Value
		}
		s.messages = append(s.messages, msg)
		writeJSON(w, 201, messageJSON(msg))
	})
	handle(http.MethodGet, `/me/messages/([^/]+)/attachments`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, msg := range s.messages {
			if msg.ID != m[1] {
				continue
			}
			out := []any{}
			for i, a := range msg.Attachments {
				out = append(out, map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "id": fmt.Sprintf("att-%d", i),
					"name": a.Name, "contentType": a.ContentType, "size": len(a.Data), "contentBytes": base64.StdEncoding.EncodeToString(a.Data)})
			}
			// Graph lists attached messages too; the connector must skip them.
			out = append(out, map[string]any{"@odata.type": "#microsoft.graph.itemAttachment", "id": "att-item", "name": "Forwarded message", "size": 10})
			writeJSON(w, 200, map[string]any{"value": out})
			return
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodPost, `/me/messages/([^/]+)/attachments`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Name         string `json:"name"`
			ContentType  string `json:"contentType"`
			ContentBytes string `json:"contentBytes"`
		}
		decode(r, &in)
		data, err := base64.StdEncoding.DecodeString(in.ContentBytes)
		if err != nil || len(data) > 3<<20 {
			writeErr(w, 400, "ErrorAttachmentSizeLimitExceeded")
			return
		}
		for _, msg := range s.messages {
			if msg.ID == m[1] && msg.IsDraft {
				msg.Attachments = append(msg.Attachments, Attachment{Name: in.Name, ContentType: in.ContentType, Data: data})
				writeJSON(w, 201, map[string]any{"id": fmt.Sprintf("att-%d", len(msg.Attachments)-1), "name": in.Name})
				return
			}
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodPost, `/me/messages/([^/]+)/attachments/createUploadSession`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Item struct {
				Name        string `json:"name"`
				Size        int    `json:"size"`
				ContentType string `json:"contentType"`
			} `json:"AttachmentItem"`
		}
		decode(r, &in)
		key := s.id("up")
		s.uploads[key] = &upload{message: m[1], name: in.Item.Name, contentType: in.Item.ContentType, size: in.Item.Size}
		writeJSON(w, 201, map[string]any{"uploadUrl": s.URL + "/upload/" + key, "nextExpectedRanges": []string{"0-"}})
	})
	handle(http.MethodPost, `/me/messages/([^/]+)/send`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, msg := range s.messages {
			if msg.ID == m[1] && msg.IsDraft {
				s.effects.Add(1)
				s.seq++
				msg.IsDraft, msg.Folder, msg.seq = false, "sentitems", s.seq
				msg.ID = "sent-" + msg.ID
				msg.ReceivedDateTime = s.now
				w.WriteHeader(202)
				return
			}
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodGet, `/me/(?:mailFolders/([^/]+)/)?messages`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		filter := r.URL.Query().Get("$filter")
		marker := ""
		if mm := regexp.MustCompile(`ep/value eq '([^']*)'`).FindStringSubmatch(filter); mm != nil {
			marker = mm[1]
		}
		var out []any
		for _, msg := range s.messages {
			if m[1] != "" && !strings.EqualFold(msg.Folder, m[1]) {
				continue
			}
			if marker != "" && msg.Marker != marker {
				continue
			}
			if strings.Contains(filter, "isRead eq false") && msg.IsRead {
				continue
			}
			if search := strings.Trim(r.URL.Query().Get("$search"), `"`); search != "" &&
				!strings.Contains(strings.ToLower(msg.Subject+" "+msg.Body), strings.ToLower(search)) {
				continue
			}
			out = append(out, messageJSON(msg))
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodGet, `/me/messages/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, msg := range s.messages {
			if msg.ID == m[1] {
				writeJSON(w, 200, messageJSON(msg))
				return
			}
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodPatch, `/me/messages/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			IsRead     *bool    `json:"isRead"`
			Categories []string `json:"categories"`
		}
		decode(r, &in)
		for _, msg := range s.messages {
			if msg.ID == m[1] {
				s.effects.Add(1)
				if in.IsRead != nil {
					msg.IsRead = *in.IsRead
				}
				if in.Categories != nil {
					msg.Categories = in.Categories
				}
				writeJSON(w, 200, messageJSON(msg))
				return
			}
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodGet, `/me/mailFolders/([^/]+)/messages/delta`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		since, _ := strconv.Atoi(r.URL.Query().Get("$deltatoken"))
		var out []any
		for _, msg := range s.messages {
			if strings.EqualFold(msg.Folder, m[1]) && msg.seq > since {
				out = append(out, messageJSON(msg))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out, "@odata.deltaLink": fmt.Sprintf("%s/v1.0/me/mailFolders/%s/messages/delta?$deltatoken=%d", s.URL, m[1], s.seq)})
	})

	// Calendar.
	handle(http.MethodGet, `/me/calendars`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"id": "cal-1", "name": "Calendar", "canEdit": true, "owner": map[string]any{"address": "pat@contoso.com"}}}})
	})
	handle(http.MethodGet, `/me/mailFolders`, func(s *Server, w http.ResponseWriter, _ *http.Request, _ []string) {
		writeJSON(w, 200, map[string]any{"value": []any{map[string]any{"id": "inbox", "displayName": "Inbox"}, map[string]any{"id": "sentitems", "displayName": "Sent Items"}}})
	})
	handle(http.MethodGet, `/me/mailFolders/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		writeJSON(w, 200, map[string]any{"id": m[1], "displayName": m[1]})
	})
	handle(http.MethodGet, `/me/(?:calendars/([^/]+)/)?calendarView`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		var out []any
		for _, e := range s.events {
			if m[1] == "" || e.CalendarID == m[1] {
				out = append(out, eventJSON(e))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})
	handle(http.MethodPost, `/me/(?:calendars/([^/]+)/)?events`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		if m[1] == "" {
			m[1] = "cal-1"
		}
		var in struct {
			Subject       string `json:"subject"`
			TransactionID string `json:"transactionId"`
			Start         struct {
				DateTime string `json:"dateTime"`
			} `json:"start"`
			End struct {
				DateTime string `json:"dateTime"`
			} `json:"end"`
			Attendees []struct {
				Email struct {
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"attendees"`
		}
		decode(r, &in)
		for _, e := range s.events {
			if in.TransactionID != "" && e.TransactionID == in.TransactionID {
				writeJSON(w, 201, eventJSON(e))
				return
			}
		}
		if in.Start.DateTime == "" || in.End.DateTime == "" {
			writeErr(w, 400, "ErrorInvalidProperty")
			return
		}
		s.effects.Add(1)
		s.seq++
		e := &Event{ID: s.id("evt"), CalendarID: m[1], Subject: in.Subject, Start: in.Start.DateTime, End: in.End.DateTime, TransactionID: in.TransactionID, seq: s.seq}
		for _, a := range in.Attendees {
			e.Attendees = append(e.Attendees, a.Email.Address)
		}
		s.events = append(s.events, e)
		writeJSON(w, 201, eventJSON(e))
	})
	handle(http.MethodGet, `/me/events/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		for _, e := range s.events {
			if e.ID == m[1] {
				writeJSON(w, 200, eventJSON(e))
				return
			}
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodPatch, `/me/events/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		var in struct {
			Subject *string `json:"subject"`
			Start   *struct {
				DateTime string `json:"dateTime"`
			} `json:"start"`
			End *struct {
				DateTime string `json:"dateTime"`
			} `json:"end"`
		}
		decode(r, &in)
		for _, e := range s.events {
			if e.ID == m[1] {
				s.effects.Add(1)
				s.seq++
				e.seq = s.seq
				if in.Subject != nil {
					e.Subject = *in.Subject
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
		}
		writeErr(w, 404, "ErrorItemNotFound")
	})
	handle(http.MethodGet, `/me/calendarView/delta`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		since, _ := strconv.Atoi(r.URL.Query().Get("$deltatoken"))
		var out []any
		for _, e := range s.events {
			if e.seq > since {
				out = append(out, eventJSON(e))
			}
		}
		writeJSON(w, 200, map[string]any{"value": out, "@odata.deltaLink": fmt.Sprintf("%s/v1.0/me/calendarView/delta?$deltatoken=%d", s.URL, s.seq)})
	})
	handle(http.MethodPost, `/me/calendar/getSchedule`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in struct {
			Schedules []string `json:"schedules"`
		}
		decode(r, &in)
		var out []any
		for _, who := range in.Schedules {
			out = append(out, map[string]any{"scheduleId": who, "availabilityView": "0020", "scheduleItems": []any{
				map[string]any{"status": "busy", "start": map[string]any{"dateTime": "2026-09-02T09:00:00"}, "end": map[string]any{"dateTime": "2026-09-02T09:15:00"}},
			}})
		}
		writeJSON(w, 200, map[string]any{"value": out})
	})

	// Subscriptions.
	handle(http.MethodPost, `/subscriptions`, func(s *Server, w http.ResponseWriter, r *http.Request, _ []string) {
		var in map[string]any
		decode(r, &in)
		if in["clientState"] == "" || in["notificationUrl"] == "" {
			writeErr(w, 400, "invalidRequest")
			return
		}
		in["id"] = s.id("sub")
		s.subs[in["id"].(string)] = in
		writeJSON(w, 201, in)
	})
	handle(http.MethodPatch, `/subscriptions/([^/]+)`, func(s *Server, w http.ResponseWriter, r *http.Request, m []string) {
		sub, ok := s.subs[m[1]]
		if !ok {
			writeErr(w, 404, "ResourceNotFound")
			return
		}
		var in map[string]any
		decode(r, &in)
		sub["expirationDateTime"] = in["expirationDateTime"]
		writeJSON(w, 200, sub)
	})
	handle(http.MethodDelete, `/subscriptions/([^/]+)`, func(s *Server, w http.ResponseWriter, _ *http.Request, m []string) {
		delete(s.subs, m[1])
		w.WriteHeader(204)
	})
	return rs
}

func messageJSON(m *Message) map[string]any {
	to := make([]any, 0, len(m.To))
	for _, a := range m.To {
		to = append(to, map[string]any{"emailAddress": map[string]any{"address": a}})
	}
	return map[string]any{
		"id": m.ID, "internetMessageId": m.InternetID, "subject": m.Subject, "isDraft": m.IsDraft, "isRead": m.IsRead,
		"bodyPreview": m.Body, "toRecipients": to, "categories": m.Categories, "conversationId": m.ConversationID,
		"body":             map[string]any{"contentType": "html", "content": "<html><body><p>" + m.Body + "</p></body></html>"},
		"hasAttachments":   len(m.Attachments) > 0,
		"from":             map[string]any{"emailAddress": map[string]any{"address": m.From}},
		"receivedDateTime": m.ReceivedDateTime.UTC().Format(time.RFC3339),
		"webLink":          "https://outlook.office365.com/owa/?ItemID=" + m.ID,
	}
}

func eventJSON(e *Event) map[string]any {
	att := make([]any, 0, len(e.Attendees))
	for _, a := range e.Attendees {
		att = append(att, map[string]any{"emailAddress": map[string]any{"address": a}})
	}
	return map[string]any{
		"id": e.ID, "subject": e.Subject, "transactionId": e.TransactionID, "attendees": att,
		"start": map[string]any{"dateTime": e.Start, "timeZone": "UTC"}, "end": map[string]any{"dateTime": e.End, "timeZone": "UTC"},
		"webLink": "https://outlook.office365.com/calendar/item/" + e.ID,
	}
}

func sortedIDs(m map[string]*Item) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
