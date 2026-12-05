package middleware

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// memStore is an in-memory IdempotencyStore that mirrors the real one's
// concurrency rule: the first claim for a key wins and a second is a no-op, just
// as the primary-key insert behaves.
type memStore struct {
	mu   sync.Mutex
	recs map[string]storage.IdempotencyRecord
	now  time.Time
}

func newMemStore() *memStore {
	return &memStore{recs: map[string]storage.IdempotencyRecord{}, now: time.Unix(1_700_000_000, 0)}
}

func (m *memStore) k(orgID, mode, apiVersion, key string) string {
	return orgID + "|" + mode + "|" + apiVersion + "|" + key
}

func (m *memStore) ClaimIdempotencyKey(_ context.Context, orgID, mode, apiVersion, key string, fp []byte, reqID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kk := m.k(orgID, mode, apiVersion, key)
	if _, ok := m.recs[kk]; ok {
		return nil // already claimed: no-op, exactly like ON CONFLICT DO NOTHING
	}
	locked := m.now
	m.recs[kk] = storage.IdempotencyRecord{OrgID: orgID, Mode: mode, APIVersion: apiVersion, Key: key, RequestFingerprint: fp, RequestID: reqID, LockedAt: &locked}
	return nil
}

func (m *memStore) GetIdempotencyKey(_ context.Context, orgID, mode, apiVersion, key string) (storage.IdempotencyRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.recs[m.k(orgID, mode, apiVersion, key)]
	if !ok {
		return storage.IdempotencyRecord{}, storage.ErrNotFound
	}
	return rec, nil
}

func (m *memStore) CompleteIdempotencyKey(_ context.Context, orgID, mode, apiVersion, key string, status int32, headers, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kk := m.k(orgID, mode, apiVersion, key)
	rec := m.recs[kk]
	s := status
	rec.ResponseStatus, rec.ResponseHeaders, rec.ResponseBody, rec.LockedAt = &s, headers, body, nil
	m.recs[kk] = rec
	return nil
}

func (m *memStore) ReleaseIdempotencyKey(_ context.Context, orgID, mode, apiVersion, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recs, m.k(orgID, mode, apiVersion, key))
	return nil
}

func (m *memStore) TakeOverStaleLock(_ context.Context, orgID, mode, apiVersion, key string, fp []byte, reqID string, cutoff time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kk := m.k(orgID, mode, apiVersion, key)
	rec, ok := m.recs[kk]
	if !ok || rec.Completed() || rec.LockedAt == nil || !rec.LockedAt.Before(cutoff) {
		return false, nil
	}
	locked := m.now
	rec.RequestFingerprint, rec.RequestID, rec.LockedAt = fp, reqID, &locked
	m.recs[kk] = rec
	return true, nil
}

// idemProbe runs one request through the idempotency link. runs counts how many
// times the handler actually executed, which is the whole point: a replay must
// not run it again.
func idemProbe(t *testing.T, store IdempotencyStore, clock stubClock, method, key, body, reqID string, runs *int) *httptest.ResponseRecorder {
	t.Helper()
	handler := Idempotency(store, testCipher(t), clock, time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*runs++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	req := httptest.NewRequest(method, "/v1/mandates", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	ctx := reqctx.WithRequestID(req.Context(), reqID)
	ctx = reqctx.WithPrincipal(ctx, reqctx.Principal{OrgID: "org_1", Mode: "live"})
	ctx = reqctx.WithAPIVersion(ctx, service.CurrentAPIVersion)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func testCipher(t *testing.T) *secrets.Cipher {
	t.Helper()
	cipher, err := secrets.NewCipher(bytes.Repeat([]byte{0x2a}, 32))
	if err != nil {
		t.Fatalf("build cipher: %v", err)
	}
	return cipher
}

func clockAt(store *memStore) stubClock { return stubClock{t: store.now} }

func TestIdempotencyFirstRequestRunsThenReplays(t *testing.T) {
	store := newMemStore()
	runs := 0

	first := idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":1}`, "req_1", &runs)
	if first.Code != http.StatusCreated || runs != 1 {
		t.Fatalf("first: code=%d runs=%d, want 201/1", first.Code, runs)
	}
	if first.Header().Get("Idempotent-Replayed") != "" {
		t.Error("first request must not be marked as a replay")
	}

	second := idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":1}`, "req_2", &runs)
	if second.Code != http.StatusCreated {
		t.Fatalf("replay: code=%d, want 201", second.Code)
	}
	if runs != 1 {
		t.Errorf("handler ran %d times; a replay must not run it again", runs)
	}
	if second.Header().Get("Idempotent-Replayed") != "true" {
		t.Error("replay must set Idempotent-Replayed: true")
	}
	if second.Body.String() != `{"ok":true}` {
		t.Errorf("replay body = %q", second.Body.String())
	}
}

func TestIdempotencySameKeyDifferentRequestIsRejected(t *testing.T) {
	store := newMemStore()
	runs := 0
	_ = idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":1}`, "req_1", &runs)

	clash := idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":2}`, "req_2", &runs)
	assertErrorCode(t, clash, http.StatusConflict, "idempotency_key_reused")
	if runs != 1 {
		t.Errorf("handler ran %d times; a reused key must not run new work", runs)
	}
}

func TestIdempotencyInFlightRequestGets409(t *testing.T) {
	store := newMemStore()
	runs := 0
	// Seed a fresh, still-held lock for the exact request the probe will send.
	fp := fingerprintRequest("POST", "/v1/mandates", []byte(`{"a":1}`))
	locked := store.now
	store.recs[store.k("org_1", "live", service.CurrentAPIVersion, "idem_1")] = storage.IdempotencyRecord{
		OrgID: "org_1", Key: "idem_1", RequestFingerprint: fp, RequestID: "req_earlier", LockedAt: &locked,
	}

	rec := idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":1}`, "req_2", &runs)
	assertErrorCode(t, rec, http.StatusConflict, "request_in_flight")
	if runs != 0 {
		t.Errorf("handler ran %d times; an in-flight duplicate must not run", runs)
	}
	// request_in_flight is one of the few retryable errors.
	if !strings.Contains(rec.Body.String(), `"retryable":true`) {
		t.Error("request_in_flight must be marked retryable")
	}
}

func TestIdempotencyStaleLockIsTakenOver(t *testing.T) {
	store := newMemStore()
	runs := 0
	fp := fingerprintRequest("POST", "/v1/mandates", []byte(`{"a":1}`))
	old := store.now.Add(-2 * time.Minute) // older than the 1-minute stale window
	store.recs[store.k("org_1", "live", service.CurrentAPIVersion, "idem_1")] = storage.IdempotencyRecord{
		OrgID: "org_1", Key: "idem_1", RequestFingerprint: fp, RequestID: "req_crashed", LockedAt: &old,
	}

	rec := idemProbe(t, store, clockAt(store), "POST", "idem_1", `{"a":1}`, "req_2", &runs)
	if rec.Code != http.StatusCreated || runs != 1 {
		t.Fatalf("takeover: code=%d runs=%d, want 201/1", rec.Code, runs)
	}
}

func TestIdempotencyServerErrorReleasesLock(t *testing.T) {
	store := newMemStore()
	handler := Idempotency(store, testCipher(t), clockAt(store), time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	req := httptest.NewRequest("POST", "/v1/mandates", strings.NewReader(`{"a":1}`))
	req.Header.Set("Idempotency-Key", "idem_1")
	ctx := reqctx.WithPrincipal(reqctx.WithRequestID(req.Context(), "req_1"), reqctx.Principal{OrgID: "org_1", Mode: "live"})
	ctx = reqctx.WithAPIVersion(ctx, service.CurrentAPIVersion)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req.WithContext(ctx))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
	if _, err := store.GetIdempotencyKey(context.Background(), "org_1", "live", service.CurrentAPIVersion, "idem_1"); err != storage.ErrNotFound {
		t.Error("a 5xx must release the key so the caller can retry, not cache the failure")
	}
}

func TestIdempotencyGetAndNoKeyBypass(t *testing.T) {
	store := newMemStore()
	runs := 0

	get := idemProbe(t, store, clockAt(store), "GET", "idem_1", "", "req_1", &runs)
	if get.Code != http.StatusCreated || runs != 1 {
		t.Fatalf("GET should bypass idempotency: code=%d runs=%d", get.Code, runs)
	}
	if len(store.recs) != 0 {
		t.Error("a GET must not touch the idempotency store")
	}

	noKey := idemProbe(t, store, clockAt(store), "POST", "", `{"a":1}`, "req_2", &runs)
	if noKey.Code != http.StatusCreated || runs != 2 {
		t.Fatalf("no-key POST should run without idempotency: code=%d runs=%d", noKey.Code, runs)
	}
	if len(store.recs) != 0 {
		t.Error("a request without a key must not touch the idempotency store")
	}
}

func TestIdempotencyScopesSameKeyByModeAndVersion(t *testing.T) {
	store := newMemStore()
	runs := 0
	call := func(mode, version, requestID string) {
		h := Idempotency(store, testCipher(t), clockAt(store), time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			runs++
			w.WriteHeader(http.StatusCreated)
		}))
		req := httptest.NewRequest(http.MethodPost, "/v1/mandates", strings.NewReader(`{"a":1}`))
		req.Header.Set("Idempotency-Key", "same")
		ctx := reqctx.WithRequestID(req.Context(), requestID)
		ctx = reqctx.WithPrincipal(ctx, reqctx.Principal{OrgID: "org_1", Mode: mode})
		ctx = reqctx.WithAPIVersion(ctx, version)
		h.ServeHTTP(httptest.NewRecorder(), req.WithContext(ctx))
	}
	call("live", service.CurrentAPIVersion, "req_live")
	call("test", service.CurrentAPIVersion, "req_test")
	call("live", "2027-01-01", "req_future")
	if runs != 3 || len(store.recs) != 3 {
		t.Fatalf("runs=%d records=%d, want independent live/test/version claims", runs, len(store.recs))
	}
}

func TestIdempotencyMultipartIsBoundaryIndependentAndDiskSpooled(t *testing.T) {
	store := newMemStore()
	runs := 0
	call := func(boundary, requestID string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if err := mw.SetBoundary(boundary); err != nil {
			t.Fatal(err)
		}
		_ = mw.WriteField("kind", "document")
		part, _ := mw.CreateFormFile("file", "large.txt")
		_, _ = part.Write(bytes.Repeat([]byte("x"), 2<<20))
		_ = mw.Close()
		h := Idempotency(store, testCipher(t), clockAt(store), time.Minute, 3<<20)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			runs++
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusCreated)
		}))
		req := httptest.NewRequest(http.MethodPost, "/v1/mandates/mnd_1/artifacts", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Idempotency-Key", "upload")
		ctx := reqctx.WithAPIVersion(reqctx.WithPrincipal(reqctx.WithRequestID(req.Context(), requestID), reqctx.Principal{OrgID: "org_1", Mode: "live"}), service.CurrentAPIVersion)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req.WithContext(ctx))
		return rec
	}
	if got := call("first-boundary", "req_1"); got.Code != http.StatusCreated {
		t.Fatalf("first upload status=%d body=%s", got.Code, got.Body.String())
	}
	if got := call("second-boundary", "req_2"); got.Code != http.StatusCreated || got.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("retry status=%d replay=%q body=%s", got.Code, got.Header().Get("Idempotent-Replayed"), got.Body.String())
	}
	if runs != 1 {
		t.Fatalf("handler ran %d times, want once", runs)
	}
}

func TestBillingCommandsBypassHTTPResponseCache(t *testing.T) {
	for _, path := range []string{"/v1/billing/topups", "/v1/billing/payment_sessions", "/v1/billing/plan_changes"} {
		t.Run(path, func(t *testing.T) {
			store := newMemStore()
			calls := 0
			handler := Idempotency(store, testCipher(t), clockAt(store), time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusCreated) }))
			for range 2 {
				request := httptest.NewRequest(http.MethodPost, path, nil)
				request.Header.Set("Idempotency-Key", "original-key")
				handler.ServeHTTP(httptest.NewRecorder(), request)
			}
			if calls != 2 || len(store.recs) != 0 {
				t.Fatalf("billing command hidden by HTTP cache: calls=%d rows=%d", calls, len(store.recs))
			}
		})
	}
}

// A cached notification preference response carries one person's email, so
// a replay must stay with that person and never serve an API key.
func TestNotificationPreferenceReplayIsPerPerson(t *testing.T) {
	store := newMemStore()
	calls := 0
	handler := Idempotency(store, testCipher(t), clockAt(store), time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusOK) }))
	send := func(user, requestID string) int {
		request := httptest.NewRequest(http.MethodPut, "/v1/notification_preferences", strings.NewReader(`{}`))
		request.Header.Set("Idempotency-Key", "original-key")
		ctx := reqctx.WithPrincipal(request.Context(), reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: user})
		ctx = reqctx.WithRequestID(ctx, requestID)
		ctx = reqctx.WithAPIVersion(ctx, service.CurrentAPIVersion)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request.WithContext(ctx))
		return response.Code
	}
	if got := send("ada", "first"); got != 200 {
		t.Fatalf("first=%d", got)
	}
	if got := send("ada", "replay"); got != 200 {
		t.Fatalf("replay=%d", got)
	}
	if got := send("", "machine"); got != 403 {
		t.Fatalf("api key replay=%d", got)
	}
	if got := send("bob", "other"); got != 409 {
		t.Fatalf("cross-person replay=%d", got)
	}
	if calls != 1 {
		t.Fatalf("side effects repeated=%d", calls)
	}
}

func TestHumanManagementReplayRechecksPermissionsAndIdentity(t *testing.T) {
	for _, path := range []string{"/v1/model_connections", "/v1/model_policy", "/v1/verified_recipients"} {
		t.Run(path, func(t *testing.T) {
			store := newMemStore()
			calls := 0
			handler := Idempotency(store, testCipher(t), clockAt(store), time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusCreated) }))
			send := func(user string, permission bool, requestID string) int {
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
				request.Header.Set("Idempotency-Key", "original-key")
				ctx := reqctx.WithPrincipal(request.Context(), reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: user, BillingAdmin: permission, RecipientAdmin: permission})
				ctx = reqctx.WithRequestID(ctx, requestID)
				ctx = reqctx.WithAPIVersion(ctx, service.CurrentAPIVersion)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request.WithContext(ctx))
				return response.Code
			}
			if got := send("human", true, "first"); got != 201 {
				t.Fatalf("first=%d", got)
			}
			if got := send("human", true, "replay"); got != 201 {
				t.Fatalf("replay=%d", got)
			}
			if got := send("", true, "machine"); got != 403 {
				t.Fatalf("machine replay=%d", got)
			}
			if got := send("human", false, "revoked"); got != 403 {
				t.Fatalf("revoked permission replay=%d", got)
			}
			if got := send("other-human", true, "other"); got != 409 {
				t.Fatalf("cross-human replay=%d", got)
			}
			if calls != 1 {
				t.Fatalf("side effects repeated=%d", calls)
			}
		})
	}
}
