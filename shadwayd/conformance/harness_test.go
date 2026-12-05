// Package conformance holds the black-box tests that prove the running service
// obeys its own contract. Every response the tests receive is validated against
// openapi/openapi.yaml through libopenapi-validator, so a handler that drifts
// from the contract — a missing field, a wrong type, an unlisted status — fails
// here, not in a customer's SDK.
//
// The whole package is test-only: the validator and the spec loader never enter
// the serving binary. It runs against a real Postgres and self-skips when
// SHADWAYD_TEST_DATABASE_URL is unset, exactly like the storage tests.
package conformance

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/pb33f/libopenapi"
	validator "github.com/pb33f/libopenapi-validator"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/app"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/builtin"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelcatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// supportAllModels is a ModelChecker that approves any model, so a conformance test
// can create a mandate without a live driver registry.
type supportAllModels struct{}

func (supportAllModels) Supports(string) bool { return true }

// noopStarter satisfies the create path's Starter without a DBOS engine: the HTTP
// contract is what these tests exercise, not the durable run. It records nothing.
type noopStarter struct{}

func (noopStarter) Start(context.Context, string) error { return nil }

type recordingApprovalWaker struct {
	calls  int
	signal agent.Signal
}

func (w *recordingApprovalWaker) WakeApproval(
	_ context.Context,
	_ string,
	_ string,
	signal agent.Signal,
	_ string,
) error {
	w.calls++
	w.signal = signal
	return nil
}

// specPath is the contract, relative to this package's directory.
const specPath = "../../openapi/openapi.yaml"

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// harness is one seeded organization, a running server over a real store, and a
// validator built from the contract.
type harness struct {
	t          *testing.T
	store      *storage.Store
	server     *httptest.Server
	validator  validator.Validator
	orgID      string
	testSecret string // a test-mode key's secret
	liveSecret string // a live-mode key's secret
	waker      *recordingApprovalWaker
	// chat answers the thread model's calls. A thread test replaces it to
	// script Shadway's replies; the default answers in plain text.
	chat chatModel
}

// chatModel is the thread model's scripted driver.
type chatModel struct {
	mu   sync.Mutex
	plan func(context.Context, modeldriver.Request) (modeldriver.Completion, error)
}

func (c *chatModel) set(plan func(context.Context, modeldriver.Request) (modeldriver.Completion, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plan = plan
}

func (c *chatModel) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	c.mu.Lock()
	plan := c.plan
	c.mu.Unlock()
	if plan == nil {
		return modeldriver.Completion{Text: "Hello.", StopReason: modeldriver.StopEndTurn}, nil
	}
	return plan(ctx, req)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping conformance test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Conformance Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	h := &harness{
		t:          t,
		store:      store,
		orgID:      orgID,
		testSecret: seedKey(t, store, orgID, "test"),
		liveSecret: seedKey(t, store, orgID, "live"),
		waker:      new(recordingApprovalWaker),
	}

	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x2a}, 32))
	if err != nil {
		t.Fatalf("build test cipher: %v", err)
	}
	key, err := signer.Generate()
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatalf("build signer: %v", err)
	}
	// An in-memory object store backs the artifact routes so the conformance
	// suite exercises the real service and handlers, including the content
	// redirect, with no bucket.
	artifacts, err := artifactstore.New(artifactstore.Deps{DB: store, Objects: memstore.New(), Clock: realClock{}},
		artifactstore.Config{MaxBytes: 1 << 20, MaxInlineTextBytes: 1 << 10, SignedURLTTL: time.Minute})
	if err != nil {
		t.Fatalf("build artifact store: %v", err)
	}
	// The protected store shares the test database; a local key provider wraps its
	// data keys under the same test cipher. This lets the suite exercise the real
	// /v1/protected handlers end to end rather than their not-implemented stubs.
	protectedStore, err := protectedstore.NewStore(
		ctx, dsn, protectedstore.NewLocalKeyProvider("v1", cipher), realClock{}.Now,
	)
	if err != nil {
		t.Fatalf("build protected store: %v", err)
	}
	t.Cleanup(protectedStore.Close)

	catalog, err := modelcatalog.Parse(metronome.StandardCatalog)
	if err != nil {
		t.Fatalf("parse model catalog: %v", err)
	}
	modelPolicy, err := modelpolicy.New(modelpolicy.Config{Store: store, Catalog: catalog, ManagedVendors: []string{"anthropic"}})
	if err != nil {
		t.Fatalf("build model policy: %v", err)
	}
	workspaceLimits, err := workspacelimits.New(workspacelimits.Config{Store: store})
	if err != nil {
		t.Fatalf("build workspace limits: %v", err)
	}

	connectorRegistry, err := builtin.New(builtin.Options{Effects: connections.StoreEffects(store)})
	if err != nil {
		t.Fatalf("build connector registry: %v", err)
	}
	connectionService, err := connections.New(connections.Config{
		Registry: connectorRegistry, Store: store, MasterKey: bytes.Repeat([]byte{0x2a}, 32),
		RedirectURL: "https://api.test/v1/connections/oauth/callback", AppBaseURL: "https://app.test",
		Providers: map[string]connections.Provider{"microsoft": {ClientID: "ms-client", ClientSecret: "ms-secret", Tenant: "common"}},
	})
	if err != nil {
		t.Fatalf("build connections: %v", err)
	}

	registry := modeldriver.NewRegistry()
	registry.Register("test", &h.chat)
	handler, closeStreams := app.BuildAPIHandler(app.APIDeps{
		Store:           store,
		ModelPolicy:     modelPolicy,
		WorkspaceLimits: workspaceLimits,
		Artifacts:       artifacts,
		ProtectedStore:  protectedStore,
		Clock:           realClock{},
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		WebhookCipher:   cipher,
		Signer:          sig,
		Models:          supportAllModels{},
		Starter:         noopStarter{},
		ApprovalWaker:   h.waker,
		// A store-only operation service answers needs through the real fold, so the
		// answer endpoint is exercised end to end without the full runtime's drivers.
		NeedAnswerer: app.OperationNeedAnswerer(operation.NewService(store, operation.WithClock(realClock{}))),
		// Fast stream pacing so streaming assertions do not wait on the
		// production poll interval.
		StreamPoll:      50 * time.Millisecond,
		StreamHeartbeat: 250 * time.Millisecond,
		// Threads chat through the scripted model and launch agents on a
		// model the permissive checker accepts.
		Registry:             registry,
		ThreadModel:          "test/chat",
		ThreadExecutionModel: "anthropic/claude-opus",
		ThreadLimits:         threads.Limits{StreamPoll: 50 * time.Millisecond, Heartbeat: 250 * time.Millisecond},
		Connections:          connectionService,
	})
	h.server = httptest.NewServer(handler)
	// The content routes answer 302 to a signed URL outside this server. The
	// suite asserts on the redirect itself, so the client must not follow it.
	h.server.Client().CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	// Streams first: Close waits for active handlers, and an open stream must
	// be told to end before the server can drain.
	t.Cleanup(h.server.Close)
	t.Cleanup(closeStreams)

	spec, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	doc, docErrs := libopenapi.NewDocument(spec)
	if docErrs != nil {
		t.Fatalf("parse spec: %v", docErrs)
	}
	v, vErrs := validator.NewValidator(doc)
	if len(vErrs) > 0 {
		t.Fatalf("build validator: %v", vErrs)
	}
	h.validator = v
	return h
}

// seedKey mints a key of the given mode straight through storage and returns its
// secret, so the tests hold a credential they can authenticate with.
func seedKey(t *testing.T, store *storage.Store, orgID, mode string) string {
	t.Helper()
	s, err := secrets.Generate(mode)
	if err != nil {
		t.Fatalf("generate %s secret: %v", mode, err)
	}
	if _, err := store.CreateApiKey(context.Background(), storage.NewApiKey{
		ID: ids.New("ak"), OrgID: orgID, Name: mode + " key", Mode: mode,
		SecretHash: s.Hash, Last4: s.Last4, Metadata: []byte(`{}`),
	}); err != nil {
		t.Fatalf("seed %s key: %v", mode, err)
	}
	return s.Token
}

// call sends a request and returns the response with its body buffered so the
// body can be both validated against the contract and asserted on. headers may
// carry extras like an Idempotency-Key.
func (h *harness) call(method, path, secret string, body any, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.server.Client().Do(req)
	if err != nil {
		h.t.Fatalf("do request: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read response body: %v", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, raw
}

// assertConforms validates a response against the contract. A fresh body reader
// is installed first because the validator consumes it.
func (h *harness) assertConforms(resp *http.Response, body []byte) {
	h.t.Helper()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	ok, errs := h.validator.ValidateHttpResponse(resp.Request, resp)
	if !ok {
		for _, e := range errs {
			h.t.Errorf("response does not conform to the contract: %s", e.Error())
		}
	}
}

// decode unmarshals a response body into v, failing the test on bad JSON.
func (h *harness) decode(body []byte, v any) {
	h.t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		h.t.Fatalf("decode body: %v (body: %s)", err, body)
	}
}
