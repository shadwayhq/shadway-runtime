package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// fakeConverger records the last convergence call so a test can prove the agent
// path triggers it with the capability set and config.
type fakeConverger struct {
	mu           sync.Mutex
	capabilities []string
	config       []byte
	calls        int
}

func (f *fakeConverger) ConvergeAgent(_ context.Context, _, _, _ string, capabilities []string, config []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.capabilities = capabilities
	f.config = config
	return nil
}

// fakeStatus returns a scripted readiness map.
type fakeStatus struct {
	status map[string]service.CapabilityReadiness
}

func (f fakeStatus) CapabilityStatuses(_ context.Context, _, _, _ string, capabilities []string) (map[string]service.CapabilityReadiness, error) {
	out := map[string]service.CapabilityReadiness{}
	for _, c := range capabilities {
		if r, ok := f.status[c]; ok {
			out[c] = r
		} else {
			out[c] = service.CapabilityReadiness{Status: "ready"}
		}
	}
	return out, nil
}

// fakeBrowserModels accepts exactly one model id.
type fakeBrowserModels struct {
	supported string
}

func (f fakeBrowserModels) SupportsBrowserModel(model string) bool {
	return model == f.supported
}

func agentsCapFixture(t *testing.T) (*service.Agents, *fakeConverger, string) {
	t.Helper()
	return agentsCapFixtureWith(t, allowAllModels{})
}

// agentsCapFixtureWith is agentsCapFixture with a caller-chosen model checker.
func agentsCapFixtureWith(t *testing.T, checker service.ModelChecker) (*service.Agents, *fakeConverger, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	store, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	orgID := ids.New("org")
	if err := store.CreateOrganization(context.Background(), orgID, "Cap Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	conv := &fakeConverger{}
	status := fakeStatus{status: map[string]service.CapabilityReadiness{
		"phone": {Status: "ready", Number: "+13025550100"},
	}}
	models := fakeBrowserModels{supported: "anthropic/claude-vision"}
	return service.NewAgents(store, conv, status, checker, models, nil), conv, orgID
}

// allowAllModels approves every model, so the capability tests exercise
// configuration validation without standing up a driver registry.
type allowAllModels struct{}

func (allowAllModels) Supports(string) bool { return true }

// rejectModels refuses one model and approves the rest.
type rejectModels struct{ refused string }

func (r rejectModels) Supports(model string) bool { return model != r.refused }

// TestAgentModelValidatedAtWrite proves an unrunnable model is refused when the
// agent is created or updated — never persisted to be discovered at first wake.
func TestAgentModelValidatedAtWrite(t *testing.T) {
	strict, _, orgID := agentsCapFixtureWith(t, rejectModels{refused: "nobody/serves-this"})
	ctx := context.Background()

	if _, err := strict.CreateAgent(ctx, orgID, "test", service.NewAgent{Name: "Bad", Model: "nobody/serves-this"}); !errors.Is(err, service.ErrModelUnsupported) {
		t.Fatalf("create with unsupported model: err = %v, want ErrModelUnsupported", err)
	}
	good, err := strict.CreateAgent(ctx, orgID, "test", service.NewAgent{Name: "Good", Model: "anthropic/claude-x"})
	if err != nil {
		t.Fatal(err)
	}
	bad := "nobody/serves-this"
	if _, err := strict.UpdateAgent(ctx, orgID, "test", good.ID, service.AgentUpdate{Model: &bad}); !errors.Is(err, service.ErrModelUnsupported) {
		t.Fatalf("update to unsupported model: err = %v, want ErrModelUnsupported", err)
	}
	reloaded, err := strict.Agent(ctx, orgID, "test", good.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Model != "anthropic/claude-x" {
		t.Errorf("a refused update must not persist; model = %q", reloaded.Model)
	}
}

// allowlistPolicy permits only the listed models; a nil list permits all.
type allowlistPolicy struct{ allowed []string }

func (p allowlistPolicy) ModelAllowed(_ context.Context, _, model string) (bool, error) {
	return p.allowed == nil || slices.Contains(p.allowed, model), nil
}

func agentsWithPolicy(t *testing.T, policy service.ModelPolicyChecker) (*service.Agents, string) {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	store, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	orgID := ids.New("org")
	if err := store.CreateOrganization(context.Background(), orgID, "Policy Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	return service.NewAgents(store, nil, nil, allowAllModels{}, nil, policy), orgID
}

func TestAgentModelPolicyAllowlist(t *testing.T) {
	agents, orgID := agentsWithPolicy(t, allowlistPolicy{allowed: []string{"anthropic/claude-sonnet-5"}})
	ctx := context.Background()
	if _, err := agents.CreateAgent(ctx, orgID, "test", service.NewAgent{Name: "Blocked", Model: "anthropic/claude-opus-5-5"}); !errors.Is(err, service.ErrModelNotAllowed) {
		t.Fatalf("create outside the allowlist: err = %v, want ErrModelNotAllowed", err)
	}
	agent, err := agents.CreateAgent(ctx, orgID, "test", service.NewAgent{Name: "Allowed", Model: "anthropic/claude-sonnet-5"})
	if err != nil {
		t.Fatal(err)
	}
	blocked := "anthropic/claude-opus-5-5"
	if _, err := agents.UpdateAgent(ctx, orgID, "test", agent.ID, service.AgentUpdate{Model: &blocked}); !errors.Is(err, service.ErrModelNotAllowed) {
		t.Fatalf("update outside the allowlist: err = %v, want ErrModelNotAllowed", err)
	}
	// Edits that leave the model alone are not re-checked.
	name := "Renamed"
	if _, err := agents.UpdateAgent(ctx, orgID, "test", agent.ID, service.AgentUpdate{Name: &name}); err != nil {
		t.Fatalf("rename: %v", err)
	}
}

func TestAgentModelPolicyUnsetKeepsFreeFormModels(t *testing.T) {
	for _, policy := range []service.ModelPolicyChecker{nil, allowlistPolicy{}} {
		agents, orgID := agentsWithPolicy(t, policy)
		agent, err := agents.CreateAgent(context.Background(), orgID, "test", service.NewAgent{Name: "Free", Model: "openrouter/some/unlisted-model"})
		if err != nil {
			t.Fatalf("free-form model refused without an allowlist: %v", err)
		}
		other := "anthropic/claude-x"
		if _, err := agents.UpdateAgent(context.Background(), orgID, "test", agent.ID, service.AgentUpdate{Model: &other}); err != nil {
			t.Fatalf("free-form update refused without an allowlist: %v", err)
		}
	}
}

func TestNewAgentsRequiresModelChecker(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewAgents without a ModelChecker must panic: a missing checker is a wiring bug, not a fail-open default")
		}
	}()
	service.NewAgents(nil, nil, nil, nil, nil, nil)
}

// TestAgentCapabilityConfigStoredAndConverged proves a create stores the config,
// triggers convergence with the capabilities and config, and reports status.
func TestAgentCapabilityConfigStoredAndConverged(t *testing.T) {
	agents, conv, orgID := agentsCapFixture(t)
	ctx := context.Background()

	agent, err := agents.CreateAgent(ctx, orgID, "test", service.NewAgent{
		Name: "Caller", Model: "anthropic/claude-x",
		Capabilities:     []string{"phone", "email"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"phone": {AreaCode: "302"}},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var storedConfig map[string]map[string]string
	if err := json.Unmarshal(agent.CapabilityConfig, &storedConfig); err != nil {
		t.Fatalf("stored config not valid JSON: %v", err)
	}
	if storedConfig["phone"]["area_code"] != "302" {
		t.Fatalf("stored config = %s, want phone area_code 302", agent.CapabilityConfig)
	}
	if conv.calls != 1 || len(conv.capabilities) != 2 {
		t.Fatalf("converge calls=%d capabilities=%v, want 1 call with both capabilities", conv.calls, conv.capabilities)
	}

	statuses, err := agents.CapabilityStatuses(ctx, orgID, "test", agent)
	if err != nil {
		t.Fatal(err)
	}
	if statuses["phone"].Status != "ready" || statuses["phone"].Number != "+13025550100" {
		t.Fatalf("phone status = %+v, want ready with a number", statuses["phone"])
	}
}

// TestAgentCapabilityConfigRejectsUnpossessed proves config that names a
// capability the agent lacks is refused.
func TestAgentCapabilityConfigRejectsUnpossessed(t *testing.T) {
	agents, _, orgID := agentsCapFixture(t)
	_, err := agents.CreateAgent(context.Background(), orgID, "test", service.NewAgent{
		Name: "Caller", Model: "anthropic/claude-x",
		Capabilities:     []string{"email"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"phone": {AreaCode: "302"}},
	})
	if !errors.Is(err, service.ErrInvalidCapabilityConfig) {
		t.Fatalf("create = %v, want ErrInvalidCapabilityConfig", err)
	}
}

// TestAgentCapabilityConfigAcceptsFamilyOfDottedCapability proves a config key
// naming a capability family ("phone") is accepted when the agent possesses any
// dotted action in it ("phone.call") — the shape real agents declare.
func TestAgentCapabilityConfigAcceptsFamilyOfDottedCapability(t *testing.T) {
	agents, _, orgID := agentsCapFixture(t)
	_, err := agents.CreateAgent(context.Background(), orgID, "test", service.NewAgent{
		Name: "Caller", Model: "anthropic/claude-x",
		Capabilities:     []string{"phone.call", "phone.get_call"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"phone": {AreaCode: "302"}},
	})
	if err != nil {
		t.Fatalf("create with family config over dotted capabilities: %v", err)
	}
}

// TestAgentCapabilityConfigBrowserModel proves a configured browser model is
// gated on the deployment's feature-aware checker: a supported model is stored,
// an unsupported one is refused, and model config on any other capability is
// refused outright.
func TestAgentCapabilityConfigBrowserModel(t *testing.T) {
	agents, _, orgID := agentsCapFixture(t)
	ctx := context.Background()

	agent, err := agents.CreateAgent(ctx, orgID, "test", service.NewAgent{
		Name: "Operator", Model: "anthropic/claude-x",
		Capabilities:     []string{"browser"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"browser": {Model: "anthropic/claude-vision"}},
	})
	if err != nil {
		t.Fatalf("create with supported browser model: %v", err)
	}
	var stored map[string]map[string]string
	if err := json.Unmarshal(agent.CapabilityConfig, &stored); err != nil {
		t.Fatal(err)
	}
	if stored["browser"]["model"] != "anthropic/claude-vision" {
		t.Fatalf("stored config = %s, want browser model", agent.CapabilityConfig)
	}

	_, err = agents.CreateAgent(ctx, orgID, "test", service.NewAgent{
		Name: "Operator", Model: "anthropic/claude-x",
		Capabilities:     []string{"browser"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"browser": {Model: "anthropic/claude-text-only"}},
	})
	if !errors.Is(err, service.ErrInvalidCapabilityConfig) {
		t.Fatalf("unsupported browser model = %v, want ErrInvalidCapabilityConfig", err)
	}

	_, err = agents.CreateAgent(ctx, orgID, "test", service.NewAgent{
		Name: "Caller", Model: "anthropic/claude-x",
		Capabilities:     []string{"phone"},
		CapabilityConfig: map[string]service.AgentCapabilityConfig{"phone": {Model: "anthropic/claude-vision"}},
	})
	if !errors.Is(err, service.ErrInvalidCapabilityConfig) {
		t.Fatalf("model on phone config = %v, want ErrInvalidCapabilityConfig", err)
	}
}

// TestAgentCapabilityConfigCutsRevision proves changing capability_config cuts a
// new agent revision, so a running mandate reproduces the exact configuration.
func TestAgentCapabilityConfigCutsRevision(t *testing.T) {
	agents, _, orgID := agentsCapFixture(t)
	ctx := context.Background()
	agent, err := agents.CreateAgent(ctx, orgID, "test", service.NewAgent{
		Name: "Caller", Model: "anthropic/claude-x", Capabilities: []string{"phone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if agent.CurrentRevision != 1 {
		t.Fatalf("fresh agent revision = %d, want 1", agent.CurrentRevision)
	}
	cfg := map[string]service.AgentCapabilityConfig{"phone": {AreaCode: "415"}}
	updated, err := agents.UpdateAgent(ctx, orgID, "test", agent.ID, service.AgentUpdate{CapabilityConfig: &cfg})
	if err != nil {
		t.Fatal(err)
	}
	if updated.CurrentRevision != 2 {
		t.Fatalf("after config change revision = %d, want 2", updated.CurrentRevision)
	}
}
