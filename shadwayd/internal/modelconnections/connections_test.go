package modelconnections

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

type memoryStore struct {
	connection storage.ModelConnection
	err        error
	plan       *storage.PlanEntitlement
	planErr    error

	usedWrites []time.Time
	failures   []string
	lastError  *string
	healthErr  error
}

func (s *memoryStore) GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error) {
	if s.planErr != nil {
		return storage.PlanEntitlement{}, s.planErr
	}
	if s.plan == nil {
		return storage.PlanEntitlement{}, storage.ErrNotFound
	}
	return *s.plan, nil
}
func (s *memoryStore) ModelConnection(context.Context, string, string) (storage.ModelConnection, error) {
	return s.connection, s.err
}
func (s *memoryStore) PutModelConnection(_ context.Context, org, vendor string, encrypted, fingerprint []byte, key string) (sqlcgen.PutModelConnectionRow, error) {
	s.connection = storage.ModelConnection{ID: "connection", Vendor: vendor, EncryptedKey: append([]byte(nil), encrypted...), Status: "active", Version: s.connection.Version + 1}
	s.lastError = nil
	return sqlcgen.PutModelConnectionRow{ID: "connection"}, nil
}
func (s *memoryStore) MarkModelConnectionUsed(_ context.Context, _, _ string, _ int64, at time.Time) error {
	s.usedWrites = append(s.usedWrites, at)
	return s.healthErr
}
func (s *memoryStore) MarkModelConnectionFailed(_ context.Context, _, _ string, version int64, _ time.Time, message string) error {
	if version != s.connection.Version {
		return nil
	}
	s.failures = append(s.failures, message)
	s.lastError = &message
	return s.healthErr
}
func (s *memoryStore) RevokeModelConnection(context.Context, string, string, string) error {
	s.connection.Status = "revoked"
	return nil
}
func (s *memoryStore) ListModelConnections(context.Context, string) ([]sqlcgen.ListModelConnectionsRow, error) {
	return nil, nil
}

type testDriver struct{}

func (testDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, nil
}

func TestCredentialsAreEncryptedTenantBoundAndRevocable(t *testing.T) {
	store := &memoryStore{}
	factoryCalls := 0
	service, err := New(store, bytes.Repeat([]byte{1}, 32), func(vendor, key string) (modeldriver.Driver, error) {
		factoryCalls++
		if vendor != "anthropic" || key != "secret-customer-key" {
			t.Fatal("factory received incorrect credential")
		}
		return testDriver{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{OrgID: "org-one", UserID: "human", CanManage: true}
	if _, err := service.Put(context.Background(), actor, "anthropic", "secret-customer-key", "create-key"); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(store.connection.EncryptedKey, []byte("secret-customer-key")) {
		t.Fatal("plaintext persisted")
	}
	ctx := admission.WithIdentity(context.Background(), admission.Identity{OrgID: actor.OrgID})
	if driver, err := service.Select(ctx, "anthropic"); err != nil || driver == nil {
		t.Fatalf("selection: %v", err)
	}
	other := admission.WithIdentity(context.Background(), admission.Identity{OrgID: "org-two"})
	if _, err := service.Select(other, "anthropic"); !errors.Is(err, ErrCredential) {
		t.Fatal("copied tenant ciphertext decrypted")
	}
	if err := service.Revoke(ctx, actor, "connection", "revoke-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Select(ctx, "anthropic"); !errors.Is(err, ErrCredential) {
		t.Fatal("revoked connection used")
	}
	store.err = errors.New("database unavailable")
	if _, err := service.Select(ctx, "anthropic"); !errors.Is(err, ErrCredential) {
		t.Fatal("database outage permitted managed fallback")
	}
	if factoryCalls != 1 {
		t.Fatalf("factory called after denial: %d", factoryCalls)
	}
	if _, err := service.Put(ctx, Actor{OrgID: actor.OrgID, CanManage: true}, "anthropic", "secret-customer-key", "machine-key"); !errors.Is(err, ErrPermission) {
		t.Fatal("machine managed credentials")
	}
}

func TestPlanRevocationBlocksBYOKWithoutManagedFallback(t *testing.T) {
	store := &memoryStore{}
	calls := 0
	service, err := New(store, bytes.Repeat([]byte{1}, 32), func(string, string) (modeldriver.Driver, error) { calls++; return testDriver{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{OrgID: "org", UserID: "human", CanManage: true}
	ctx := admission.WithIdentity(context.Background(), admission.Identity{OrgID: actor.OrgID})
	if _, err := service.Put(ctx, actor, "anthropic", "customer-secret", "put"); err != nil {
		t.Fatal(err)
	}
	store.plan = &storage.PlanEntitlement{}
	if _, err := service.Select(ctx, "anthropic"); !errors.Is(err, ErrCredential) {
		t.Fatalf("plan denial selected credentials: %v", err)
	}
	if _, err := service.Put(ctx, actor, "anthropic", "replacement-secret", "rotate"); !errors.Is(err, ErrEntitlement) {
		t.Fatalf("plan denial allowed rotation: %v", err)
	}
	store.planErr = errors.New("database unavailable")
	if _, err := service.Select(ctx, "anthropic"); !errors.Is(err, ErrCredential) {
		t.Fatalf("plan outage selected credentials: %v", err)
	}
	if err := service.Revoke(ctx, actor, "connection", "revoke"); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatal("driver constructed after plan denial")
	}
}

// scriptedDriver returns err on every call.
type scriptedDriver struct{ err error }

func (d *scriptedDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, d.err
}

func healthFixture(t *testing.T) (*Service, *memoryStore, *scriptedDriver, context.Context, *time.Time) {
	t.Helper()
	store := &memoryStore{}
	vendor := &scriptedDriver{}
	service, err := New(store, bytes.Repeat([]byte{1}, 32), func(string, string) (modeldriver.Driver, error) { return vendor, nil })
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	actor := Actor{OrgID: "org", UserID: "human", CanManage: true}
	if _, err := service.Put(context.Background(), actor, "anthropic", "customer-secret", "put"); err != nil {
		t.Fatal(err)
	}
	return service, store, vendor, admission.WithIdentity(context.Background(), admission.Identity{OrgID: actor.OrgID}), &now
}

func planOnce(ctx context.Context, t *testing.T, service *Service) error {
	t.Helper()
	driver, err := service.Select(ctx, "anthropic")
	if err != nil || driver == nil {
		t.Fatalf("selection: %v", err)
	}
	_, err = driver.Plan(ctx, modeldriver.Request{})
	return err
}

func TestSuccessfulCallsRecordUseAtMostOncePerMinute(t *testing.T) {
	service, store, _, ctx, now := healthFixture(t)
	for range 5 {
		if err := planOnce(ctx, t, service); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.usedWrites) != 1 {
		t.Fatalf("%d use writes for a burst of calls, want 1", len(store.usedWrites))
	}
	*now = now.Add(59 * time.Second)
	if err := planOnce(ctx, t, service); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Second)
	if err := planOnce(ctx, t, service); err != nil {
		t.Fatal(err)
	}
	if len(store.usedWrites) != 2 || !store.usedWrites[1].Equal(*now) {
		t.Fatalf("use writes = %v, want a second write after a minute", store.usedWrites)
	}
}

func TestHealthWriteFailureNeverFailsTheCall(t *testing.T) {
	service, store, vendor, ctx, _ := healthFixture(t)
	store.healthErr = errors.New("database unavailable")
	if err := planOnce(ctx, t, service); err != nil {
		t.Fatalf("a failed use write failed the call: %v", err)
	}
	authErr := modeldriver.NewError("anthropic", modeldriver.ClassAuth, 401, "authentication_error", "invalid x-api-key", nil)
	vendor.err = authErr
	if err := planOnce(ctx, t, service); !errors.Is(err, authErr) {
		t.Fatalf("err = %v, want the vendor's own error", err)
	}
}

func TestAuthFailureIsRecordedAndRotationClearsIt(t *testing.T) {
	service, store, vendor, ctx, _ := healthFixture(t)
	vendor.err = modeldriver.NewError("anthropic", modeldriver.ClassTransient, 503, "overloaded", "", nil)
	_ = planOnce(ctx, t, service)
	if len(store.failures) != 0 {
		t.Fatal("a transient failure was recorded as a key problem")
	}
	vendor.err = modeldriver.NewError("anthropic", modeldriver.ClassAuth, 401, "authentication_error", "invalid x-api-key", nil)
	_ = planOnce(ctx, t, service)
	if len(store.failures) != 1 || store.failures[0] != "Anthropic rejected the key." {
		t.Fatalf("failures = %v", store.failures)
	}
	if _, err := service.Put(context.Background(), Actor{OrgID: "org", UserID: "human", CanManage: true}, "anthropic", "rotated-secret", "rotate"); err != nil {
		t.Fatal(err)
	}
	if store.lastError != nil {
		t.Fatal("rotation kept the old key's error")
	}
}
