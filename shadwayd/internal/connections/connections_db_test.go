package connections

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/broker"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

func testStore(t *testing.T) (*storage.Store, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	s, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(s.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	org := ids.New("org")
	if _, err := pool.Exec(ctx, `insert into organizations (id, name, default_api_version) values ($1, 'Conn Org', '2026-08-12')`, org); err != nil {
		t.Fatal(err)
	}
	return s, org
}

// vendor is a fake authorization server plus a fake API with one trigger.
type vendor struct {
	srv       *httptest.Server
	mu        sync.Mutex
	codes     map[string]string // code → verifier challenge seen
	refreshes atomic.Int32
	accessOK  map[string]bool
	items     []string
	subs      atomic.Int32
	renewals  atomic.Int32
	// deadRefresh makes the authorization server refuse every refresh.
	deadRefresh atomic.Bool
}

func newVendor(t *testing.T) *vendor {
	v := &vendor{codes: map[string]string{}, accessOK: map[string]bool{"at-initial": true}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "good-code" || r.Form.Get("code_verifier") == "" || r.Form.Get("client_secret") != "csecret" {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			// id token payload {"email":"pat@example.com","tid":"tenant-1"}
			_, _ = w.Write([]byte(`{"access_token":"at-initial","refresh_token":"rt-1","expires_in":3600,"scope":"toy.read toy.write","id_token":"e30.eyJlbWFpbCI6InBhdEBleGFtcGxlLmNvbSIsInRpZCI6InRlbmFudC0xIn0.sig"}`))
		case "refresh_token":
			if r.Form.Get("refresh_token") == "rt-dead" || v.deadRefresh.Load() {
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				return
			}
			n := v.refreshes.Add(1)
			tok := "at-refreshed-" + string(rune('0'+n))
			v.mu.Lock()
			v.accessOK[tok] = true
			v.mu.Unlock()
			_, _ = w.Write([]byte(`{"access_token":"` + tok + `","refresh_token":"rt-` + string(rune('1'+n)) + `","expires_in":3600}`))
		}
	})
	mux.HandleFunc("GET /api/items", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		v.mu.Lock()
		ok := v.accessOK[tok]
		items := append([]string(nil), v.items...)
		v.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	})
	v.srv = httptest.NewServer(mux)
	t.Cleanup(v.srv.Close)
	return v
}

func (v *vendor) add(item string) {
	v.mu.Lock()
	v.items = append(v.items, item)
	v.mu.Unlock()
}

type toy struct{ v *vendor }

func (c toy) Manifest() connectors.Manifest {
	return connectors.Manifest{
		ID: "toy_app", Name: "Toy", Domain: "toy.example.com", Description: "Toy.", Status: connectors.StatusAvailable,
		Auth: connectors.Auth{Kind: connectors.AuthOAuth2, OAuth2: &connectors.OAuth2{
			Provider: "toy", AuthorizeURL: c.v.srv.URL + "/{tenant}/authorize", TokenURL: c.v.srv.URL + "/token",
			AdminConsentURL: c.v.srv.URL + "/{tenant}/adminconsent", PKCE: true,
			Scopes: []connectors.OAuthScope{{Name: "toy.read", Purpose: "Read items."}, {Name: "toy.write", Purpose: "Write items."}, {Name: "toy.admin", Purpose: "Manage items."}},
		}, Broker: &connectors.Broker{Toolkit: "toy"}},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataStatic, Description: "Static."},
		Objects: []connectors.Object{{Name: "item", Label: "Item", Operations: []string{connectors.OpLookup},
			Fields: []connectors.Field{{Key: "name", Label: "Name", Type: connectors.TypeString, Role: connectors.RoleRecord}}}},
		Triggers: []connectors.Trigger{{Key: "new_item", Label: "New item", Kind: connectors.TriggerWebhook,
			Webhook: &connectors.WebhookSpec{Subscribe: "POST /subs", Verification: "clientState", MaxLifetimeMinutes: 60, RenewBeforeMinutes: 30},
			Poll:    connectors.PollSpec{Cursor: "count", IntervalSeconds: 300}}},
		Limits: connectors.Limits{RequestsPerSecond: 5, Burst: 5, Concurrency: 2, Pagination: "none"},
		Errors: []connectors.ErrorRule{{Match: "http:400", Code: connectors.CodeBadInput}, {Match: "http:404", Code: connectors.CodeNotFound},
			{Match: "http:403", Code: connectors.CodeRejected}, {Match: "http:503", Code: connectors.CodeUnavailable}, {Match: "http:504", Code: connectors.CodeUnknownOutcome}},
		Templates: []connectors.Template{{ID: "toy_template", Name: "T", Description: "T.", Kind: connectors.TemplateAction, Graph: json.RawMessage(`{}`)}},
	}
}
func (c toy) Metadata(context.Context, connectors.Connection, connectors.Scope) (connectors.Catalog, error) {
	return connectors.Catalog{}, nil
}
func (c toy) Do(context.Context, connectors.Connection, connectors.Request) (connectors.Response, error) {
	return connectors.Response{}, nil
}
func (c toy) Verify(context.Context, connectors.Connection, connectors.Request, connectors.Response) (connectors.Observation, error) {
	return connectors.Observation{}, nil
}
func (c toy) items(ctx context.Context, conn connectors.Connection) ([]string, error) {
	resp, err := conn.HTTP.Get(c.v.srv.URL + "/api/items")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, connectors.Errorf(connectors.CodeRejected, "refused")
	}
	var body struct{ Items []string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return body.Items, nil
}
func (c toy) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	if _, err := c.items(ctx, conn); err != nil {
		return connectors.TestResult{}, err
	}
	return connectors.TestResult{OK: true, Message: "The connection works."}, nil
}
func (c toy) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	trigger := w.Trigger
	items, err := c.items(ctx, conn)
	if err != nil {
		return connectors.PollResult{}, err
	}
	seen := 0
	if cursor != "" {
		seen = len(strings.Split(cursor, ","))
		if cursor == "-" {
			seen = 0
		}
	}
	res := connectors.PollResult{Cursor: strings.Join(items, ",")}
	if res.Cursor == "" {
		res.Cursor = "-"
	}
	if cursor == "" {
		return res, nil
	}
	for _, it := range items[seen:] {
		res.Events = append(res.Events, connectors.TriggerEvent{Trigger: trigger, ItemID: it, Key: "item:" + it, Data: map[string]any{"name": it}})
	}
	return res, nil
}
func (c toy) Subscribe(_ context.Context, _ connectors.Connection, w connectors.Watch, target connectors.WebhookTarget) (connectors.Subscription, error) {
	trigger := w.Trigger
	c.v.subs.Add(1)
	return connectors.Subscription{ID: target.ID, Trigger: trigger, VendorID: "vsub-1", ExpiresAt: target.Until}, nil
}
func (c toy) Renew(_ context.Context, _ connectors.Connection, sub connectors.Subscription, until time.Time) (connectors.Subscription, error) {
	c.v.renewals.Add(1)
	sub.ExpiresAt = until
	return sub, nil
}
func (c toy) Unsubscribe(context.Context, connectors.Connection, connectors.Subscription) error {
	return nil
}
func (c toy) Accept(_ connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	if token := d.Query.Get("validationToken"); token != "" {
		return connectors.Acceptance{Status: 200, ContentType: "text/plain", Body: []byte(token)}, nil
	}
	if !webhook.EqualSecret(secret, d.Header.Get("X-Client-State")) {
		return connectors.Acceptance{}, webhook.ErrUnverified
	}
	return connectors.Acceptance{Status: http.StatusAccepted, Nudge: true}, nil
}

func later() connectors.Manifest {
	return connectors.Manifest{ID: "later_app", Name: "Later", Domain: "later.example.com", Description: "Soon.",
		Status: connectors.StatusComingSoon, Objects: []connectors.Object{{Name: "thing", Label: "Thing"}}}
}

type fixture struct {
	svc     *Service
	store   *storage.Store
	watches *Watches
	vendor  *vendor
	actor   Actor
	now     time.Time
}

func newFixture(t *testing.T, mutate func(*Config)) *fixture {
	t.Helper()
	store, org := testStore(t)
	v := newVendor(t)
	reg, err := connectors.NewRegistry([]connectors.Connector{toy{v: v}}, []connectors.Manifest{later()})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{store: store, vendor: v, actor: Actor{OrgID: org, Mode: "test", UserID: "user_1"}, now: time.Now()}
	cfg := Config{
		Registry: reg, Store: store, MasterKey: testKey,
		RedirectURL: "https://api.test/v1/connections/oauth/callback", AppBaseURL: "https://app.test", HookBaseURL: "https://api.test",
		Providers: map[string]Provider{"toy": {ClientID: "cid", ClientSecret: "csecret", Tenant: "contoso"}},
		Transport: v.srv.Client().Transport, Now: func() time.Time { return f.now },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	f.svc, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.watches = NewWatches(f.svc, store)
	return f
}

// connect runs the whole OAuth flow and returns the active connection id.
func (f *fixture) connect(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	conn, next, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "toy_app"})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if conn.Status != "pending" || next.Kind != "redirect" {
		t.Fatalf("begin = %+v %+v", conn, next)
	}
	u, _ := url.Parse(next.URL)
	q := u.Query()
	if !strings.Contains(u.Path, "/contoso/authorize") || q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("redirect_uri") != "https://api.test/v1/connections/oauth/callback" {
		t.Fatalf("authorize url = %s", next.URL)
	}
	result := f.svc.Callback(ctx, url.Values{"state": {q.Get("state")}, "code": {"good-code"}})
	if result.Status != "connected" || !strings.HasPrefix(result.Next, "https://app.test/connected?") {
		t.Fatalf("callback = %+v", result)
	}
	replay := f.svc.Callback(ctx, url.Values{"state": {q.Get("state")}, "code": {"good-code"}})
	if replay.Status != "failed" || replay.Reason != "expired" {
		t.Fatalf("a state must be single use: %+v", replay)
	}
	return conn.ID
}

func TestConnectOAuthFlow(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	id := f.connect(t)
	got, err := f.svc.Get(ctx, f.actor, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "active" || got.AccountLabel != "pat@example.com" || got.Settings["tenant_id"] != "tenant-1" || len(got.GrantedScopes) != 2 {
		t.Fatalf("connection = %+v", got)
	}
	secret, err := f.store.ConnectionSecret(ctx, f.actor.OrgID, f.actor.Mode, id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secret.EncryptedCredentials), "at-initial") || strings.Contains(string(secret.EncryptedCredentials), "rt-1") {
		t.Fatal("credentials are stored in the clear")
	}
	other := Actor{OrgID: f.actor.OrgID, Mode: "live", UserID: "user_1"}
	if _, err := f.svc.Get(ctx, other, id); err != ErrNotFound {
		t.Fatalf("a connection must not be visible in the other mode: %v", err)
	}

	result, err := f.svc.Test(ctx, f.actor, id)
	if err != nil {
		t.Fatal(err)
	}
	if result.OK || len(result.Missing) != 1 || result.Missing[0].Scope != "toy.admin" || !strings.Contains(result.Message, "Manage items.") {
		t.Fatalf("test result = %+v", result)
	}
}

func TestCallbackRejectsForgedAndDeniedStates(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	if r := f.svc.Callback(ctx, url.Values{"state": {"forged.state"}, "code": {"good-code"}}); r.Status != "failed" || r.Reason != "invalid_state" {
		t.Fatalf("forged = %+v", r)
	}
	_, next, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "toy_app"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(next.URL)
	r := f.svc.Callback(ctx, url.Values{"state": {u.Query().Get("state")}, "error": {"access_denied"}})
	if r.Status != "failed" || r.Reason != "denied" || !strings.Contains(r.Next, "reason=denied") {
		t.Fatalf("denied = %+v", r)
	}
}

func TestAdminConsentThenAuthorize(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	_, next, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "toy_app", AdminConsent: true})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(next.URL)
	if !strings.Contains(u.Path, "/contoso/adminconsent") {
		t.Fatalf("admin consent url = %s", next.URL)
	}
	r := f.svc.Callback(ctx, url.Values{"state": {u.Query().Get("state")}, "admin_consent": {"True"}, "tenant": {"t"}})
	if r.Status != "continue" || !strings.Contains(r.Next, "/contoso/authorize") {
		t.Fatalf("continue = %+v", r)
	}
	nu, _ := url.Parse(r.Next)
	if done := f.svc.Callback(ctx, url.Values{"state": {nu.Query().Get("state")}, "code": {"good-code"}}); done.Status != "connected" {
		t.Fatalf("done = %+v", done)
	}
}

func TestOpenRefreshesAndRecordsHealth(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	id := f.connect(t)
	f.now = f.now.Add(2 * time.Hour) // the first token expired
	conn, err := f.svc.Open(ctx, f.actor.OrgID, f.actor.Mode, id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(conn.String(), "at-") {
		t.Fatal("connection rendered a token")
	}
	resp, err := conn.HTTP.Get(f.vendor.srv.URL + "/api/items")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("call after refresh: %v %v", resp, err)
	}
	resp.Body.Close()
	if f.vendor.refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d", f.vendor.refreshes.Load())
	}
	// A second opener sees the stored, refreshed token and does not refresh.
	conn2, _ := f.svc.Open(ctx, f.actor.OrgID, f.actor.Mode, id)
	resp, err = conn2.HTTP.Get(f.vendor.srv.URL + "/api/items")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("second call: %v %v", resp, err)
	}
	resp.Body.Close()
	if f.vendor.refreshes.Load() != 1 {
		t.Fatalf("a stored fresh token must be reused, refreshes = %d", f.vendor.refreshes.Load())
	}
	got, _ := f.svc.Get(ctx, f.actor, id)
	if got.LastUsedAt == nil {
		t.Fatal("use not recorded")
	}

	// Revoking the vendor's acceptance of every token flags the connection.
	f.vendor.mu.Lock()
	f.vendor.accessOK = map[string]bool{}
	f.vendor.mu.Unlock()
	f.vendor.deadRefresh.Store(true)
	resp, err = conn2.HTTP.Get(f.vendor.srv.URL + "/api/items")
	if err == nil {
		resp.Body.Close()
	}
	got, _ = f.svc.Get(ctx, f.actor, id)
	if got.Status != "needs_attention" || !strings.Contains(got.LastError, "Reconnect") {
		t.Fatalf("after refusal: %+v", got)
	}
	if _, err := f.svc.Open(ctx, f.actor.OrgID, f.actor.Mode, id); connectors.CodeOf(err) != connectors.CodeRejected {
		t.Fatalf("open of a flagged connection: %v", err)
	}
}

func TestDeleteErasesCredentials(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	id := f.connect(t)
	if err := f.svc.Delete(ctx, Actor{OrgID: f.actor.OrgID, Mode: f.actor.Mode}, id); err != ErrPermission {
		t.Fatalf("an API key cannot delete: %v", err)
	}
	if err := f.svc.Delete(ctx, f.actor, id); err != nil {
		t.Fatal(err)
	}
	secret, err := f.store.ConnectionSecret(ctx, f.actor.OrgID, f.actor.Mode, id)
	if err != nil || secret.Status != "revoked" || secret.EncryptedCredentials != nil {
		t.Fatalf("after delete: %+v %v", secret.Status, err)
	}
	if err := f.svc.Delete(ctx, f.actor, id); err != ErrNotFound {
		t.Fatalf("second delete: %v", err)
	}
	list, _ := f.svc.List(ctx, f.actor, "", nil, "", 10)
	if len(list) != 0 {
		t.Fatalf("revoked connections are not listed: %+v", list)
	}
}

func TestCatalogAvailabilityAndRequests(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, func(c *Config) { c.Providers = nil })
	entry, err := f.svc.CatalogEntry(ctx, f.actor.OrgID, "toy_app")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Availability.State != StateNotConfigured || !strings.Contains(entry.Availability.Reason, "SHADWAYD_TOY_OAUTH_CLIENT_ID") {
		t.Fatalf("availability = %+v", entry.Availability)
	}
	if _, _, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "toy_app"}); err == nil {
		t.Fatal("an unconfigured app must not start connecting")
	}
	if _, _, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "later_app"}); err != ErrComingSoon {
		t.Fatalf("coming soon: %v", err)
	}
	if _, err := f.svc.RequestApp(ctx, f.actor, "later_app", "Sync RFIs to our tracker"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestApp(ctx, f.actor, "later_app", "Sync RFIs and submittals"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RequestApp(ctx, f.actor, "toy_app", ""); err == nil {
		t.Fatal("an available app cannot be requested")
	}
	cat, err := f.svc.Catalog(ctx, f.actor.OrgID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cat) != 2 || cat[1].Manifest.ID != "later_app" || cat[1].Requested != 1 || cat[1].Availability.State != StateComingSoon {
		t.Fatalf("catalog = %+v", cat)
	}
}

func TestBrokerFallback(t *testing.T) {
	ctx := context.Background()
	var linked atomic.Int32
	brokerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/connected_accounts/link":
			linked.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["auth_config_id"] != "ac_toy" || !strings.Contains(body["callback_url"], "state=") {
				w.WriteHeader(400)
				return
			}
			_, _ = w.Write([]byte(`{"redirect_url":"https://broker/consent","connected_account_id":"ca_1"}`))
		case r.URL.Path == "/connected_accounts/ca_1":
			_, _ = w.Write([]byte(`{"id":"ca_1","status":"ACTIVE"}`))
		}
	}))
	defer brokerSrv.Close()
	b, _ := broker.New(broker.Config{APIKey: "k", BaseURL: brokerSrv.URL, HTTPClient: brokerSrv.Client()})
	f := newFixture(t, func(c *Config) {
		c.Providers = nil
		c.Broker = b
		c.BrokerAuthConfigs = map[string]string{"toy": "ac_toy"}
	})
	if a := f.svc.Availability(toy{v: f.vendor}.Manifest()); a.State != StateAvailable || a.Via != ViaBroker {
		t.Fatalf("availability = %+v", a)
	}
	conn, next, err := f.svc.Begin(ctx, f.actor, BeginParams{ConnectorID: "toy_app"})
	if err != nil || next.URL != "https://broker/consent" {
		t.Fatalf("begin: %v %+v", err, next)
	}
	// The broker returns the person to our callback with the state we gave it.
	st := f.lastBrokerState(t, conn.ID)
	r := f.svc.Callback(ctx, url.Values{"state": {st}, "status": {"success"}, "connected_account_id": {"ca_1"}})
	if r.Status != "connected" {
		t.Fatalf("callback = %+v", r)
	}
	got, _ := f.svc.Get(ctx, f.actor, conn.ID)
	if !got.Brokered || got.Status != "active" {
		t.Fatalf("brokered connection = %+v", got)
	}
}

// lastBrokerState re-signs a fresh state for the connection's pending broker
// step, standing in for the value the broker would echo. The flow under test
// is the callback's handling of it.
func (f *fixture) lastBrokerState(t *testing.T, connectionID string) string {
	t.Helper()
	conn, err := f.store.Connection(context.Background(), f.actor.OrgID, f.actor.Mode, connectionID)
	if err != nil {
		t.Fatal(err)
	}
	state, nonce, err := newStateForTest(testKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.saveState(context.Background(), conn, "broker", nonce, statePayload{ConnectorID: "toy_app", BrokerAccount: "ca_1"}); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestEffectsClaimOnce(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	id := f.connect(t)
	eff := f.svc.Effects()
	conn := connectors.Connection{ID: id}
	req := connectors.Request{Object: "item", Operation: connectors.OpCreate, Params: map[string]any{"name": "a"}, IdempotencyKey: "key-1"}
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = connectors.Once(ctx, eff, conn, req, nil, func(context.Context) (map[string]any, error) {
				calls.Add(1)
				time.Sleep(10 * time.Millisecond)
				return map[string]any{"id": "x"}, nil
			})
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent claims dispatched %d times", calls.Load())
	}
	resp, err := connectors.Once(ctx, eff, conn, req, nil, nil)
	if err != nil || resp.Output["id"] != "x" {
		t.Fatalf("replay = %+v %v", resp, err)
	}
}

func TestWatchPollDedupeAndDelivery(t *testing.T) {
	f := newFixture(t, nil)
	ctx := context.Background()
	id := f.connect(t)
	pool, _ := pgxpool.New(ctx, os.Getenv(dbtest.EnvDatabaseURL))
	defer pool.Close()
	// Renewal and polling scan every workspace; earlier runs' watches would
	// otherwise be driven through this run's fake vendor.
	if _, err := pool.Exec(ctx, `delete from connector_watches where connection_id in (select id from connections where connector_id = 'toy_app')`); err != nil {
		t.Fatal(err)
	}
	f.vendor.add("old")
	watch, err := f.watches.Watch(ctx, f.actor.OrgID, f.actor.Mode, id, "new_item", map[string]string{"list": "a"})
	if err != nil {
		t.Fatal(err)
	}
	if f.vendor.subs.Load() != 1 {
		t.Fatal("a webhook trigger subscribes")
	}
	f.vendor.add("new1")

	// A delivery with the wrong shared secret is refused.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ingress/connectors/"+watch.HookID, strings.NewReader(`{}`))
	req.SetPathValue("hook", watch.HookID)
	req.Header.Set("X-Client-State", "wrong")
	f.watches.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unverified delivery = %d", rec.Code)
	}
	// The validation handshake echoes the token.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/ingress/connectors/"+watch.HookID+"?validationToken=abc", nil)
	req.SetPathValue("hook", watch.HookID)
	f.watches.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "abc" {
		t.Fatalf("handshake = %d %q", rec.Code, rec.Body.String())
	}
	// A verified delivery nudges the poll.
	for range 2 {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/ingress/connectors/"+watch.HookID, strings.NewReader(`{}`))
		req.SetPathValue("hook", watch.HookID)
		req.Header.Set("X-Client-State", f.watches.secret(watch.ID))
		f.watches.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("delivery = %d", rec.Code)
		}
	}
	polled, err := f.watches.PollDue(ctx)
	if err != nil || polled < 1 {
		t.Fatalf("poll: %d %v", polled, err)
	}
	count := func() int {
		var n int
		_ = pool.QueryRow(ctx, `select count(*) from connector_events where watch_id = $1`, watch.ID).Scan(&n)
		return n
	}
	if count() != 1 {
		t.Fatalf("events = %d, want 1 (history must not fire)", count())
	}
	// Re-polling the same cursor range records nothing new.
	_ = f.store.NudgeConnectorWatch(ctx, watch.ID, f.now)
	_, _ = pool.Exec(ctx, `update connector_watches set cursor = 'old' where id = $1`, watch.ID)
	_, _ = f.watches.PollDue(ctx)
	if count() != 1 {
		t.Fatalf("redelivered change recorded twice: %d", count())
	}

	// Renewal happens inside the renew-before window.
	// (Other runs' watches share the database, so only this watch is checked.)
	var before time.Time
	_ = pool.QueryRow(ctx, `select subscription_expires_at from connector_watches where id = $1`, watch.ID).Scan(&before)
	if _, err := f.watches.RenewDue(ctx); err != nil || f.vendor.renewals.Load() != 0 {
		t.Fatalf("renewed outside the window: %v renewals=%d", err, f.vendor.renewals.Load())
	}
	f.now = f.now.Add(45 * time.Minute)
	if _, err := f.watches.RenewDue(ctx); err != nil || f.vendor.renewals.Load() != 1 {
		t.Fatalf("renew: %v renewals=%d", err, f.vendor.renewals.Load())
	}
	var after time.Time
	_ = pool.QueryRow(ctx, `select subscription_expires_at from connector_watches where id = $1`, watch.ID).Scan(&after)
	if !after.After(before) {
		t.Fatalf("expiry not extended: %v -> %v", before, after)
	}
	if err := f.watches.Unwatch(ctx, f.actor.OrgID, f.actor.Mode, id, "new_item", map[string]string{"list": "a"}); err != nil {
		t.Fatal(err)
	}
}
