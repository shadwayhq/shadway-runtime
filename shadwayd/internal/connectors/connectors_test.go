package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type memEffects struct {
	mu      sync.Mutex
	records map[EffectKey]Effect
}

func newMemEffects() *memEffects { return &memEffects{records: make(map[EffectKey]Effect)} }

func (m *memEffects) Claim(_ context.Context, key EffectKey, fp []byte) (Effect, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.records[key]
	if ok && existing.State != EffectReleased {
		return existing, false, nil
	}
	m.records[key] = Effect{State: EffectPending, Fingerprint: fp}
	return Effect{}, true, nil
}

func (m *memEffects) Complete(_ context.Context, key EffectKey, e Effect) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[key] = e
	return nil
}

func validManifest() Manifest {
	return Manifest{
		ID: "toy_app", Name: "Toy", Domain: "toy.example.com", Description: "A toy.", Status: StatusAvailable,
		Auth: Auth{Kind: AuthOAuth2, OAuth2: &OAuth2{
			Provider: "toy", AuthorizeURL: "https://toy/auth", TokenURL: "https://toy/token",
			Scopes: []OAuthScope{{Name: "rw", Purpose: "Read and write rows."}},
		}},
		Scopes:   []ScopeLevel{{Key: "book", Label: "Book"}, {Key: "table", Label: "Table", Parent: "book"}},
		Metadata: MetadataSource{Kind: MetadataEndpoint, Description: "Columns."},
		Objects: []Object{{
			Name: "row", Label: "Row", Operations: []string{OpLookup, OpCreate},
			Fields:      []Field{{Key: "name", Label: "Name", Type: TypeString, Role: RoleRecord}},
			Idempotency: Idempotency{Strategy: IdempotencyStoreClaimed, Notes: "Claimed."},
			Effects:     map[string]EffectType{OpCreate: EffectCreate},
			Verify:      map[string]VerifyTemplate{OpCreate: {Operation: OpLookup, By: "id"}},
		}},
		Triggers: []Trigger{{Key: "new_row", Label: "New row", Object: "row", Kind: TriggerPoll, Poll: PollSpec{Cursor: "count", IntervalSeconds: 60}}},
		Limits:   Limits{RequestsPerSecond: 1, Burst: 1, Concurrency: 1, Pagination: "none"},
		Errors: []ErrorRule{
			{Match: "http:400", Code: CodeBadInput}, {Match: "http:404", Code: CodeNotFound},
			{Match: "http:403", Code: CodeRejected}, {Match: "http:429", Code: CodeUnavailable},
			{Match: "http:504", Code: CodeUnknownOutcome},
		},
		Templates: []Template{{ID: "add_row", Name: "Add a row", Description: "Adds a row.", Kind: TemplateAction, Graph: json.RawMessage(`{"nodes":[]}`)}},
	}
}

func TestManifestValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Manifest)
		wantErr string
	}{
		{name: "valid", mutate: func(*Manifest) {}},
		{name: "bad id", mutate: func(m *Manifest) { m.ID = "Toy-App" }, wantErr: "snake_case"},
		{name: "bad domain", mutate: func(m *Manifest) { m.Domain = "https://toy.com" }, wantErr: "bare domain"},
		{name: "missing verify", mutate: func(m *Manifest) { m.Objects[0].Verify = nil }, wantErr: "no verify template"},
		{name: "bad role", mutate: func(m *Manifest) { m.Objects[0].Fields[0].Role = "money" }, wantErr: "role"},
		{name: "undocumented idempotency", mutate: func(m *Manifest) { m.Objects[0].Idempotency.Notes = "" }, wantErr: "documented"},
		{name: "unmapped code", mutate: func(m *Manifest) { m.Errors = m.Errors[:4] }, wantErr: "unknown_outcome"},
		{name: "webhook without spec", mutate: func(m *Manifest) { m.Triggers[0].Kind = TriggerWebhook }, wantErr: "subscribes"},
		{name: "template graph", mutate: func(m *Manifest) { m.Templates[0].Graph = json.RawMessage(`[1]`) }, wantErr: "JSON object"},
		{name: "scope parent order", mutate: func(m *Manifest) { m.Scopes[1].Parent = "nope" }, wantErr: "parent"},
		{name: "coming soon needs objects", mutate: func(m *Manifest) { m.Status = StatusComingSoon; m.Objects = nil }, wantErr: "planned objects"},
		{name: "coming soon minimal", mutate: func(m *Manifest) {
			*m = Manifest{ID: "later", Name: "Later", Domain: "later.com", Description: "Soon.", Status: StatusComingSoon,
				Objects: []Object{{Name: "thing", Label: "Thing"}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validManifest()
			tc.mutate(&m)
			err := m.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

type toyConnector struct{ m Manifest }

func (c toyConnector) Manifest() Manifest { return c.m }
func (c toyConnector) Metadata(context.Context, Connection, Scope) (Catalog, error) {
	return Catalog{}, nil
}
func (c toyConnector) Do(context.Context, Connection, Request) (Response, error) {
	return Response{}, nil
}
func (c toyConnector) Verify(context.Context, Connection, Request, Response) (Observation, error) {
	return Observation{}, nil
}

func TestRegistry(t *testing.T) {
	later := Manifest{ID: "later", Name: "Aardvark", Domain: "later.com", Description: "Soon.", Status: StatusComingSoon,
		Objects: []Object{{Name: "thing", Label: "Thing"}}}
	r, err := NewRegistry([]Connector{toyConnector{m: validManifest()}}, []Manifest{later})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if _, ok := r.Get("toy_app"); !ok {
		t.Error("toy_app not found")
	}
	if _, ok := r.Get("later"); ok {
		t.Error("coming-soon entry must have no adapter")
	}
	list := r.List()
	if len(list) != 2 || list[0].ID != "toy_app" || list[1].ID != "later" {
		t.Errorf("List order = %v, want buildable first", list)
	}

	if _, err := NewRegistry([]Connector{toyConnector{m: validManifest()}, toyConnector{m: validManifest()}}, nil); err == nil {
		t.Error("duplicate ids must be refused")
	}
	if _, err := NewRegistry(nil, []Manifest{validManifest()}); err == nil {
		t.Error("an available listing without an adapter must be refused")
	}
}

func TestOnce(t *testing.T) {
	conn := Connection{ID: "con_1"}
	req := Request{Object: "row", Operation: OpCreate, Params: map[string]any{"a": 1.0}, IdempotencyKey: "k1"}

	t.Run("replay returns first outcome", func(t *testing.T) {
		effects, calls := newMemEffects(), 0
		dispatch := func(context.Context) (map[string]any, error) { calls++; return map[string]any{"id": "r1"}, nil }
		first, err := Once(context.Background(), effects, conn, req, nil, dispatch)
		if err != nil {
			t.Fatal(err)
		}
		second, err := Once(context.Background(), effects, conn, req, nil, dispatch)
		if err != nil || calls != 1 || second.Output["id"] != first.Output["id"] {
			t.Fatalf("replay: calls=%d out=%v err=%v", calls, second.Output, err)
		}
	})
	t.Run("reused key for different request", func(t *testing.T) {
		effects := newMemEffects()
		dispatch := func(context.Context) (map[string]any, error) { return map[string]any{}, nil }
		if _, err := Once(context.Background(), effects, conn, req, nil, dispatch); err != nil {
			t.Fatal(err)
		}
		other := req
		other.Params = map[string]any{"a": 2.0}
		if _, err := Once(context.Background(), effects, conn, other, nil, dispatch); CodeOf(err) != CodeBadInput {
			t.Fatalf("err = %v, want bad_input", err)
		}
	})
	t.Run("unknown outcome stays pending and needs a probe", func(t *testing.T) {
		effects, calls := newMemEffects(), 0
		dispatch := func(context.Context) (map[string]any, error) {
			calls++
			return nil, Errorf(CodeUnknownOutcome, "timeout")
		}
		resp, err := Once(context.Background(), effects, conn, req, nil, dispatch)
		if CodeOf(err) != CodeUnknownOutcome || !resp.Indeterminate {
			t.Fatalf("first: %v %v", resp, err)
		}
		resp, err = Once(context.Background(), effects, conn, req, nil, dispatch)
		if CodeOf(err) != CodeUnknownOutcome || !resp.Indeterminate || calls != 1 {
			t.Fatalf("replay without probe must not dispatch: calls=%d err=%v", calls, err)
		}
		found := func(context.Context) (map[string]any, bool, error) { return map[string]any{"id": "adopted"}, true, nil }
		resp, err = Once(context.Background(), effects, conn, req, found, dispatch)
		if err != nil || resp.Output["id"] != "adopted" || calls != 1 {
			t.Fatalf("probe adoption: %v %v calls=%d", resp, err, calls)
		}
	})
	t.Run("authoritative miss dispatches", func(t *testing.T) {
		effects, calls := newMemEffects(), 0
		_, _, _ = effects.Claim(context.Background(), EffectKey{ConnectionID: conn.ID, IdempotencyKey: "k1"}, Fingerprint(req))
		miss := func(context.Context) (map[string]any, bool, error) { return nil, false, nil }
		dispatch := func(context.Context) (map[string]any, error) { calls++; return map[string]any{"id": "r2"}, nil }
		resp, err := Once(context.Background(), effects, conn, req, miss, dispatch)
		if err != nil || calls != 1 || resp.Output["id"] != "r2" {
			t.Fatalf("miss: %v %v calls=%d", resp, err, calls)
		}
	})
	t.Run("definitive failure replays as failure", func(t *testing.T) {
		effects, calls := newMemEffects(), 0
		dispatch := func(context.Context) (map[string]any, error) { calls++; return nil, Errorf(CodeRejected, "no") }
		_, _ = Once(context.Background(), effects, conn, req, nil, dispatch)
		_, err := Once(context.Background(), effects, conn, req, nil, dispatch)
		if CodeOf(err) != CodeRejected || calls != 1 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	})
	t.Run("retryable failure releases the claim", func(t *testing.T) {
		effects, calls := newMemEffects(), 0
		dispatch := func(context.Context) (map[string]any, error) {
			calls++
			if calls == 1 {
				return nil, &Error{Code: CodeUnavailable, Message: "slow down", Retryable: true}
			}
			return map[string]any{"id": "r3"}, nil
		}
		_, _ = Once(context.Background(), effects, conn, req, nil, dispatch)
		resp, err := Once(context.Background(), effects, conn, req, nil, dispatch)
		if err != nil || calls != 2 || resp.Output["id"] != "r3" {
			t.Fatalf("resp=%v err=%v calls=%d", resp, err, calls)
		}
	})
	t.Run("missing key", func(t *testing.T) {
		noKey := req
		noKey.IdempotencyKey = ""
		if _, err := Once(context.Background(), newMemEffects(), conn, noKey, nil, nil); CodeOf(err) != CodeBadInput {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestErrors(t *testing.T) {
	cause := errors.New("vendor said: token abc123 expired")
	err := fmt.Errorf("wrapped: %w", Wrap(CodeRejected, cause, "The app refused the credential."))
	if CodeOf(err) != CodeRejected {
		t.Errorf("CodeOf = %q", CodeOf(err))
	}
	if strings.Contains(err.Error(), "abc123") || strings.Contains(MessageOf(err), "abc123") {
		t.Error("the vendor's message must not reach the rendered error")
	}
	if !errors.Is(err, cause) {
		t.Error("the cause must stay reachable for logs")
	}
	if CodeOf(errors.New("boom")) != CodeUnavailable || CodeOf(nil) != "" {
		t.Error("CodeOf fallbacks")
	}
}

type secretTransport struct{ token string }

func (s secretTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New(s.token)
}

func TestConnectionRedacts(t *testing.T) {
	conn := Connection{ID: "con_1", ConnectorID: "toy", Settings: map[string]string{"email": "a@b.c"},
		HTTP: &http.Client{Transport: secretTransport{token: "SECRET-TOKEN"}}}
	for _, rendered := range []string{fmt.Sprint(conn), fmt.Sprintf("%+v", conn), fmt.Sprintf("%#v", conn), fmt.Sprintf("%v", &conn)} {
		if strings.Contains(rendered, "SECRET") {
			t.Errorf("rendered connection leaks: %s", rendered)
		}
	}
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "conn", conn)
	if strings.Contains(buf.String(), "SECRET") || !strings.Contains(buf.String(), "con_1") {
		t.Errorf("log = %s", buf.String())
	}
}

func TestGuessRole(t *testing.T) {
	cases := map[string]string{
		"Invoice Total": RoleAmount, "Currency": RoleCurrency, "Vendor Email": RoleRecipient,
		"SSN": RoleSensitive, "Notes": RoleFreeText, "PO Number": RoleRecord,
	}
	for name, want := range cases {
		if got := GuessRole(name); got != want {
			t.Errorf("GuessRole(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestLocationFieldsAreDeclaredByConnectors(t *testing.T) {
	m := Manifest{
		Objects: []Object{{Name: "row", Fields: []Field{
			Location(Field{Key: "sheet"}), {Key: "values", Operations: []string{OpCreate}}, {Key: "match_value", Operations: []string{OpLookup}},
		}}},
		Operations: []Operation{{Name: "share", Fields: []Field{Location(Field{Key: "file_id"}), {Key: "email"}}}},
	}
	create := m.FieldsOf("row", OpCreate, "")
	if len(create) != 2 || !create[0].Location || create[1].Key != "values" || create[1].Location {
		t.Fatalf("create fields = %+v", create)
	}
	if share := m.FieldsOf("", OpCall, "share"); len(share) != 2 || !share[0].Location {
		t.Fatalf("share fields = %+v", share)
	}
	if got := m.FieldsOf("nope", OpCreate, ""); got != nil {
		t.Fatalf("unknown object fields = %+v", got)
	}
}

func TestToolsNameOperationsTheManifestOffers(t *testing.T) {
	m := validManifest()
	m.Tools = []Tool{{Name: "toy.add_row", Object: "row", Operation: OpCreate, Description: "Add a row."}}
	if err := m.Validate(); err != nil {
		t.Fatalf("a valid tool was refused: %v", err)
	}
	if tool, ok := m.Tool("toy.add_row"); !ok || tool.Object != "row" {
		t.Fatalf("Tool = %+v, %v", tool, ok)
	}
	cases := []struct {
		name string
		tool Tool
	}{
		{"an operation the object does not offer", Tool{Name: "toy.drop_row", Object: "row", Operation: OpDelete, Description: "Drop."}},
		{"no app prefix", Tool{Name: "add_row", Object: "row", Operation: OpCreate, Description: "Add."}},
		{"no description", Tool{Name: "toy.add", Object: "row", Operation: OpCreate}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validManifest()
			m.Tools = []Tool{tc.tool}
			if err := m.Validate(); err == nil {
				t.Fatal("Validate accepted it")
			}
		})
	}
}
