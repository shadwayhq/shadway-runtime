package modelpolicy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelcatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

type memoryStore struct {
	policy      *storage.ModelPolicy
	policyErr   error
	connections map[string]string // vendor -> status
	connErr     error
	puts        int
}

func (s *memoryStore) ModelPolicy(context.Context, string) (storage.ModelPolicy, error) {
	if s.policyErr != nil {
		return storage.ModelPolicy{}, s.policyErr
	}
	if s.policy == nil {
		return storage.ModelPolicy{}, storage.ErrNotFound
	}
	return *s.policy, nil
}

func (s *memoryStore) PutModelPolicy(_ context.Context, _, _ string, p storage.ModelPolicy) (storage.ModelPolicy, error) {
	s.puts++
	p.UpdatedAt = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	s.policy = &p
	return p, nil
}

func (s *memoryStore) ModelConnection(_ context.Context, _, vendor string) (storage.ModelConnection, error) {
	if s.connErr != nil {
		return storage.ModelConnection{}, s.connErr
	}
	status, ok := s.connections[vendor]
	if !ok {
		return storage.ModelConnection{}, storage.ErrNotFound
	}
	return storage.ModelConnection{Vendor: vendor, Status: status}, nil
}

func (s *memoryStore) ListModelConnections(context.Context, string) ([]sqlcgen.ListModelConnectionsRow, error) {
	var rows []sqlcgen.ListModelConnectionsRow
	for vendor, status := range s.connections {
		rows = append(rows, sqlcgen.ListModelConnectionsRow{Vendor: vendor, Status: status})
	}
	return rows, s.connErr
}

func newService(t *testing.T, store *memoryStore, managed ...string) *Service {
	t.Helper()
	catalog, err := modelcatalog.Parse(metronome.StandardCatalog)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Store: store, Catalog: catalog, ManagedVendors: managed})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ptr(s string) *string { return &s }

var admin = Actor{OrgID: "org", UserID: "human", CanManage: true}

func TestPolicyDefaultsWithoutAStoredRow(t *testing.T) {
	p, err := newService(t, &memoryStore{}).Policy(context.Background(), "org")
	if err != nil {
		t.Fatal(err)
	}
	if p.DefaultModel != nil || p.AllowedModels != nil || p.CustomerKeysOnly || p.UpdatedAt != nil {
		t.Fatalf("default policy = %+v, want all null/false", p)
	}
}

func TestUpdateValidates(t *testing.T) {
	many := make([]string, 0, MaxAllowedModels+1)
	for i := range MaxAllowedModels + 1 {
		many = append(many, fmt.Sprintf("anthropic/model-%d", i))
	}
	cases := []struct {
		name      string
		policy    Policy
		wantParam string
	}{
		{name: "unknown id", policy: Policy{AllowedModels: []string{"anthropic/claude-nope"}}, wantParam: "allowed_models"},
		{name: "duplicate", policy: Policy{AllowedModels: []string{"anthropic/claude-sonnet-5", "anthropic/claude-sonnet-5"}}, wantParam: "allowed_models"},
		{name: "empty list", policy: Policy{AllowedModels: []string{}}, wantParam: "allowed_models"},
		{name: "too many", policy: Policy{AllowedModels: many}, wantParam: "allowed_models"},
		{name: "unknown default", policy: Policy{DefaultModel: ptr("openrouter/unknown")}, wantParam: "default_model"},
		{name: "default not allowed", policy: Policy{DefaultModel: ptr("anthropic/claude-opus-5-5"), AllowedModels: []string{"anthropic/claude-sonnet-5"}}, wantParam: "default_model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &memoryStore{}
			_, err := newService(t, store).Update(context.Background(), admin, tc.policy)
			var input *InputError
			if !errors.As(err, &input) || input.Param != tc.wantParam || input.Message == "" {
				t.Fatalf("err = %v, want an InputError on %s", err, tc.wantParam)
			}
			if store.puts != 0 {
				t.Fatal("an invalid policy was stored")
			}
		})
	}
}

func TestUpdateStoresAValidPolicy(t *testing.T) {
	store := &memoryStore{}
	p, err := newService(t, store).Update(context.Background(), admin, Policy{
		DefaultModel: ptr("anthropic/claude-sonnet-5"), AllowedModels: []string{"anthropic/claude-sonnet-5", "dashscope/qwen3.8-max"}, CustomerKeysOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if *p.DefaultModel != "anthropic/claude-sonnet-5" || len(p.AllowedModels) != 2 || !p.CustomerKeysOnly || p.UpdatedAt == nil {
		t.Fatalf("saved policy = %+v", p)
	}
}

func TestUpdateRequiresAHumanAdmin(t *testing.T) {
	store := &memoryStore{}
	s := newService(t, store)
	for _, actor := range []Actor{{OrgID: "org", CanManage: true}, {OrgID: "org", UserID: "human"}} {
		if _, err := s.Update(context.Background(), actor, Policy{}); !errors.Is(err, ErrPermission) {
			t.Fatalf("actor %+v: err = %v, want ErrPermission", actor, err)
		}
	}
	if store.puts != 0 {
		t.Fatal("an unauthorized policy was stored")
	}
}

func TestCredentialResolution(t *testing.T) {
	cases := []struct {
		name             string
		customerKey      bool
		managed          bool
		customerKeysOnly bool
		want             string
	}{
		{name: "own key wins", customerKey: true, managed: true, want: CredentialCustomer},
		{name: "own key under customer-only", customerKey: true, managed: true, customerKeysOnly: true, want: CredentialCustomer},
		{name: "own key without managed", customerKey: true, want: CredentialCustomer},
		{name: "managed key", managed: true, want: CredentialShadway},
		{name: "customer-only refuses managed", managed: true, customerKeysOnly: true, want: CredentialUnavailable},
		{name: "no key at all", want: CredentialUnavailable},
		{name: "no key, customer-only", customerKeysOnly: true, want: CredentialUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Credential(tc.customerKey, tc.managed, tc.customerKeysOnly); got != tc.want {
				t.Fatalf("Credential = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestModelsView(t *testing.T) {
	store := &memoryStore{
		policy: &storage.ModelPolicy{
			DefaultModel:  ptr("openrouter/openai/gpt-6-sol"),
			AllowedModels: []string{"openrouter/openai/gpt-6-sol", "anthropic/claude-sonnet-5"},
		},
		connections: map[string]string{"anthropic": "active", "dashscope": "revoked"},
	}
	models, err := newService(t, store, "openrouter").Models(context.Background(), "org")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Model{}
	for _, m := range models {
		byID[m.Catalog.ID] = m
	}
	cases := []struct {
		id             string
		wantManaged    bool
		wantAllowed    bool
		wantDefault    bool
		wantCredential string
	}{
		{id: "anthropic/claude-sonnet-5", wantAllowed: true, wantCredential: CredentialCustomer},
		{id: "openrouter/openai/gpt-6-sol", wantManaged: true, wantAllowed: true, wantDefault: true, wantCredential: CredentialShadway},
		{id: "openrouter/openai/gpt-6-luna", wantManaged: true, wantCredential: CredentialShadway},
		{id: "dashscope/qwen3.8-max", wantCredential: CredentialUnavailable},
	}
	for _, tc := range cases {
		m := byID[tc.id]
		if m.Managed != tc.wantManaged || m.Allowed != tc.wantAllowed || m.Default != tc.wantDefault || m.Credential != tc.wantCredential {
			t.Errorf("%s = %+v", tc.id, m)
		}
	}
}

func identityContext(org string) context.Context {
	return admission.WithIdentity(context.Background(), admission.Identity{OrgID: org})
}

func TestCheck(t *testing.T) {
	allowlist := &storage.ModelPolicy{AllowedModels: []string{"anthropic/claude-sonnet-5"}}
	customerOnly := &storage.ModelPolicy{CustomerKeysOnly: true}
	cases := []struct {
		name             string
		store            *memoryStore
		model            string
		wantCode         string
		wantCustomerOnly bool
	}{
		{name: "no policy allows free-form models", store: &memoryStore{}, model: "anything-at-all"},
		{name: "allowed model", store: &memoryStore{policy: allowlist}, model: "claude-sonnet-5"},
		{name: "disallowed model", store: &memoryStore{policy: allowlist}, model: "claude-opus-5-5", wantCode: modeldriver.CodeModelNotAllowed},
		{name: "customer-only with a key", store: &memoryStore{policy: customerOnly, connections: map[string]string{"anthropic": "active"}}, model: "claude-sonnet-5", wantCustomerOnly: true},
		{name: "customer-only without a key", store: &memoryStore{policy: customerOnly}, model: "claude-sonnet-5", wantCode: modeldriver.CodeCustomerKeyRequired},
		{name: "customer-only with a revoked key", store: &memoryStore{policy: customerOnly, connections: map[string]string{"anthropic": "revoked"}}, model: "claude-sonnet-5", wantCode: modeldriver.CodeCustomerKeyRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := newService(t, tc.store, "anthropic").Check(identityContext("org"), "anthropic", tc.model)
			var policyErr *modeldriver.Error
			if tc.wantCode != "" {
				if !errors.As(err, &policyErr) || policyErr.Code != tc.wantCode {
					t.Fatalf("err = %v, want %s", err, tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if decision.CustomerOnly != tc.wantCustomerOnly {
				t.Fatalf("CustomerOnly = %v", decision.CustomerOnly)
			}
		})
	}
}

func TestCheckFiltersFallbacksAgainstTheAllowlist(t *testing.T) {
	store := &memoryStore{policy: &storage.ModelPolicy{AllowedModels: []string{"anthropic/claude-sonnet-5", "anthropic/claude-haiku-4-5"}}}
	decision, err := newService(t, store).Check(identityContext("org"), "anthropic", "claude-sonnet-5")
	if err != nil {
		t.Fatal(err)
	}
	if decision.Allows == nil || !decision.Allows("claude-haiku-4-5") || decision.Allows("claude-opus-5-5") {
		t.Fatal("fallback filter does not match the allowlist")
	}
}

func TestCheckExemptsInternalCalls(t *testing.T) {
	store := &memoryStore{policyErr: errors.New("never read")}
	ctx := admission.WithInternalCall(context.Background())
	if _, err := newService(t, store).Check(ctx, "anthropic", "claude-opus-5-5"); err != nil {
		t.Fatalf("internal call refused: %v", err)
	}
}

func TestCheckFailsClosed(t *testing.T) {
	cases := []struct {
		name  string
		ctx   context.Context
		store *memoryStore
	}{
		{name: "policy lookup fails", ctx: identityContext("org"), store: &memoryStore{policyErr: errors.New("database unavailable")}},
		{name: "connection lookup fails", ctx: identityContext("org"), store: &memoryStore{policy: &storage.ModelPolicy{CustomerKeysOnly: true}, connErr: errors.New("database unavailable")}},
		{name: "no tenant", ctx: context.Background(), store: &memoryStore{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := newService(t, tc.store).Check(tc.ctx, "anthropic", "claude-sonnet-5"); err == nil {
				t.Fatal("call allowed without a readable policy")
			}
		})
	}
}
