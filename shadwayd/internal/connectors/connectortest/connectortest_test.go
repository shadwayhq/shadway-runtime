package connectortest

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// toyBackend is a notes API: POST /notes creates, GET /notes lists, and a
// fault can be injected for the next request.
type toyBackend struct {
	srv        *httptest.Server
	mu         sync.Mutex
	notes      []map[string]any
	dispatches atomic.Int32
	fault      atomic.Int32
}

func newToyBackend(t *testing.T) *toyBackend {
	b := &toyBackend{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer toy-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f := b.fault.Swap(0); f != 0 {
			w.WriteHeader(int(f))
			_, _ = w.Write([]byte(`{"error":"toy-secret echoed by a careless vendor"}`))
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			b.dispatches.Add(1)
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			note := map[string]any{"id": "n" + strconv.Itoa(len(b.notes)+1), "text": in["text"], "marker": in["marker"]}
			b.notes = append(b.notes, note)
			_ = json.NewEncoder(w).Encode(note)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"notes": b.notes})
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

type toyConnector struct {
	backend *toyBackend
	effects connectors.Effects
}

func toyManifest() connectors.Manifest {
	return connectors.Manifest{
		ID: "toy_notes", Name: "Toy Notes", Domain: "toy.example.com", Description: "Notes.", Status: connectors.StatusAvailable,
		Auth:     connectors.Auth{Kind: connectors.AuthAPIToken, Fields: []connectors.AuthField{{Key: "api_token", Label: "Token", Secret: true, Required: true}}},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataStatic, Description: "Static."},
		Objects: []connectors.Object{{
			Name: "note", Label: "Note", Operations: []string{connectors.OpLookup, connectors.OpCreate},
			Fields: []connectors.Field{
				{Key: "id", Label: "ID", Type: connectors.TypeString, Role: connectors.RoleRecord, ReadOnly: true},
				{Key: "text", Label: "Text", Type: connectors.TypeString, Role: connectors.RoleFreeText},
				{Key: "notes", Label: "Notes", Type: connectors.TypeList, Role: connectors.RoleNone, ReadOnly: true},
			},
			Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "marker", Notes: "Marker field."},
			Effects:     map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate},
			Verify:      map[string]connectors.VerifyTemplate{connectors.OpCreate: {Operation: connectors.OpLookup, By: "id", Compare: []string{"text"}}},
		}},
		Triggers: []connectors.Trigger{{Key: "new_note", Label: "New note", Object: "note", Kind: connectors.TriggerPoll,
			Poll: connectors.PollSpec{Cursor: "count", IntervalSeconds: 60}}},
		Limits: connectors.Limits{RequestsPerSecond: 100, Burst: 100, Concurrency: 4, Pagination: "none"},
		Errors: []connectors.ErrorRule{{Match: "http:400", Code: connectors.CodeBadInput}, {Match: "http:404", Code: connectors.CodeNotFound},
			{Match: "http:403", Code: connectors.CodeRejected}, {Match: "http:429", Code: connectors.CodeUnavailable}, {Match: "http:500", Code: connectors.CodeUnknownOutcome}},
		Templates: []connectors.Template{{ID: "add_note", Name: "Add a note", Description: "Adds a note.", Kind: connectors.TemplateAction, Graph: json.RawMessage(`{"nodes":[]}`)}},
	}
}

func (c *toyConnector) Manifest() connectors.Manifest { return toyManifest() }

func (c *toyConnector) client(conn connectors.Connection) *rest.Client {
	return &rest.Client{HTTP: conn.HTTP, BaseURL: c.backend.srv.URL, Sleep: func(context.Context, time.Duration) error { return nil }, Attempts: 1}
}

func (c *toyConnector) list(ctx context.Context, conn connectors.Connection) ([]map[string]any, error) {
	var out struct {
		Notes []map[string]any `json:"notes"`
	}
	_, err := c.client(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: "/notes"}, &out)
	return out.Notes, err
}

func (c *toyConnector) Metadata(context.Context, connectors.Connection, connectors.Scope) (connectors.Catalog, error) {
	return connectors.Catalog{Objects: []connectors.ObjectMeta{{Name: "note", Label: "Note", Fields: toyManifest().Objects[0].Fields}}}, nil
}

func (c *toyConnector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	if req.Operation == connectors.OpLookup {
		notes, err := c.list(ctx, conn)
		if err != nil {
			return connectors.Response{}, err
		}
		items := make([]any, 0, len(notes))
		for _, n := range notes {
			items = append(items, map[string]any{"id": n["id"], "text": n["text"]})
		}
		return connectors.Response{Output: map[string]any{"notes": items}}, nil
	}
	marker := connectors.Marker(conn, req.IdempotencyKey)
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		notes, err := c.list(ctx, conn)
		if err != nil {
			return nil, false, err
		}
		for _, n := range notes {
			if n["marker"] == marker {
				return map[string]any{"id": n["id"], "text": n["text"]}, true, nil
			}
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var note map[string]any
		_, err := c.client(conn).Do(ctx, rest.Call{Method: http.MethodPost, Path: "/notes", JSON: map[string]any{"text": req.Params["text"], "marker": marker}}, &note)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": note["id"], "text": note["text"]}, nil
	})
}

func (c *toyConnector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	notes, err := c.list(ctx, conn)
	if err != nil {
		return connectors.Observation{}, err
	}
	for _, n := range notes {
		if n["id"] == prior.Output["id"] {
			return connectors.Observation{Found: true, Matches: n["text"] == req.Params["text"], Output: map[string]any{"id": n["id"]}}, nil
		}
	}
	return connectors.Observation{}, nil
}

func (c *toyConnector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	trigger := w.Trigger
	notes, err := c.list(ctx, conn)
	if err != nil {
		return connectors.PollResult{}, err
	}
	next := strconv.Itoa(len(notes))
	if cursor == "" {
		return connectors.PollResult{Cursor: next}, nil
	}
	seen, _ := strconv.Atoi(cursor)
	var res connectors.PollResult
	for _, n := range notes[min(seen, len(notes)):] {
		id, _ := n["id"].(string)
		res.Events = append(res.Events, connectors.TriggerEvent{Trigger: trigger, ItemID: id, Key: "note:" + id, Data: map[string]any{"text": n["text"]}})
	}
	res.Cursor = next
	return res, nil
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestRunPassesConformingConnector(t *testing.T) {
	backend := newToyBackend(t)
	Run(t, Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return &toyConnector{backend: backend, effects: effects}
		},
		Connection: func(*testing.T) connectors.Connection {
			return connectors.Connection{ID: "con_toy", ConnectorID: "toy_notes", HTTP: &http.Client{Transport: bearer{token: "toy-secret"}}}
		},
		Secrets:    []string{"toy-secret"},
		Dispatches: func() int { return int(backend.dispatches.Load()) },
		Cases: map[string]Case{
			"note.lookup": {Request: connectors.Request{Object: "note", Operation: connectors.OpLookup}},
			"note.create": {Request: connectors.Request{Object: "note", Operation: connectors.OpCreate, Params: map[string]any{"text": "hi"}, IdempotencyKey: "k1"}},
		},
		Errors: []ErrorCase{
			{Name: "not found", Request: connectors.Request{Object: "note", Operation: connectors.OpLookup}, Arrange: func(*testing.T) { backend.fault.Store(404) }, WantCode: connectors.CodeNotFound},
			{Name: "forbidden", Request: connectors.Request{Object: "note", Operation: connectors.OpLookup}, Arrange: func(*testing.T) { backend.fault.Store(403) }, WantCode: connectors.CodeRejected},
			{Name: "throttled", Request: connectors.Request{Object: "note", Operation: connectors.OpLookup}, Arrange: func(*testing.T) { backend.fault.Store(429) }, WantCode: connectors.CodeUnavailable},
			{Name: "server error on write", Request: connectors.Request{Object: "note", Operation: connectors.OpCreate, Params: map[string]any{"text": "x"}, IdempotencyKey: "k-err"},
				Arrange: func(*testing.T) { backend.fault.Store(500) }, WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{{}},
		Triggers: map[string]TriggerCase{"new_note": {Change: func(*testing.T) {
			backend.mu.Lock()
			backend.notes = append(backend.notes, map[string]any{"id": "n-ext", "text": "external"})
			backend.mu.Unlock()
		}}},
	})
}

func TestCheckCoverage(t *testing.T) {
	m := toyManifest()
	err := checkCoverage(m, Spec{Cases: map[string]Case{"note.lookup": {}}, Triggers: map[string]TriggerCase{"new_note": {}}})
	if err == nil {
		t.Fatal("a missing write fixture must fail coverage")
	}
	err = checkCoverage(m, Spec{Cases: map[string]Case{"note.lookup": {}, "note.create": {}, "note.delete": {}}, Triggers: map[string]TriggerCase{"new_note": {}}})
	if err == nil {
		t.Fatal("an undeclared fixture must fail coverage")
	}
}

func TestCheckOutputCatchesUndeclared(t *testing.T) {
	obj := toyManifest().Objects[0]
	if err := checkOutput(obj, map[string]any{"id": "1", "access_token": "x"}); err == nil {
		t.Fatal("undeclared output key accepted")
	}
	obj.Dynamic = true
	if err := checkOutput(obj, map[string]any{"Any Column": "x"}); err != nil {
		t.Fatalf("dynamic object: %v", err)
	}
}

func TestFindSecretInWalksNested(t *testing.T) {
	v := map[string]any{"a": []any{map[string]any{"b": "prefix-SECRET-suffix"}}}
	if hit := findSecretIn(v, []string{"SECRET"}); hit != "$.a[0].b" {
		t.Fatalf("hit = %q", hit)
	}
	type s struct {
		Name  string
		Inner []connectors.Option
	}
	if hit := findSecretIn(s{Inner: []connectors.Option{{ID: "x", Label: "SECRET"}}}, []string{"SECRET"}); hit == "" {
		t.Fatal("struct walk missed the secret")
	}
	if findSecretIn(map[string]any{"a": "clean"}, []string{"SECRET"}) != "" {
		t.Fatal("false positive")
	}
}

func TestMemoryEffectsInterrupt(t *testing.T) {
	m := NewMemoryEffects()
	key := connectors.EffectKey{ConnectionID: "c", IdempotencyKey: "k"}
	_, fresh, _ := m.Claim(context.Background(), key, []byte("fp"))
	_ = m.Complete(context.Background(), key, connectors.Effect{State: connectors.EffectSucceeded, Fingerprint: []byte("fp")})
	m.Interrupt(key)
	rec, again, _ := m.Claim(context.Background(), key, []byte("fp"))
	if !fresh || again || rec.State != connectors.EffectPending {
		t.Fatalf("fresh=%v again=%v state=%v", fresh, again, rec.State)
	}
}
