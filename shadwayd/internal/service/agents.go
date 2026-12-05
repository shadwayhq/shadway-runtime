package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Agents is the use-cases behind the agent endpoints. An agent is a reusable
// reasoning configuration; the interesting rule it enforces is revision
// immutability, and that lives one layer down in storage — the service's job is
// to scope every call to the caller's organization and mode, shape pages, and
// (for managed capabilities) trigger convergence and report readiness.
type Agents struct {
	store         *storage.Store
	converger     AgentConverger
	status        CapabilityStatusReader
	models        ModelChecker
	browserModels BrowserModelChecker
	policy        ModelPolicyChecker
}

// ModelPolicyChecker reports whether a workspace's model policy permits a
// provider-qualified model id. The app implements it over modelpolicy; nil
// means no policy applies, so every runnable model is accepted.
type ModelPolicyChecker interface {
	ModelAllowed(ctx context.Context, orgID, model string) (bool, error)
}

// AgentConverger reconciles an agent's managed capabilities with its declared
// configuration after a write. The app implements it over the phone binding; it
// is nil when no managed provider needs convergence.
type AgentConverger interface {
	ConvergeAgent(ctx context.Context, orgID, mode, agentID string, capabilities []string, capabilityConfig []byte) error
}

// CapabilityStatusReader computes an agent's per-capability readiness for the
// response. The app implements it; it is nil when nothing computes status.
type CapabilityStatusReader interface {
	CapabilityStatuses(ctx context.Context, orgID, mode, agentID string, capabilities []string) (map[string]CapabilityReadiness, error)
}

// CapabilityReadiness is one capability's computed status for the agent view.
type CapabilityReadiness struct {
	Status   string
	Number   string
	Resource string
	Detail   string
}

// AgentCapabilityConfig is the per-capability desired configuration. Its JSON
// shape matches the convergence layer's expectations (country/area_code/resource
// for phone), so the marshaled map round-trips straight to the converger. Model
// is browser-only: the reasoning model driving that agent's browser runs,
// pinned per revision like every other config field.
type AgentCapabilityConfig struct {
	Country  string `json:"country,omitempty"`
	AreaCode string `json:"area_code,omitempty"`
	Resource string `json:"resource,omitempty"`
	Model    string `json:"model,omitempty"`
}

// BrowserModelChecker reports whether a qualified model id can drive the
// browser reasoner — screenshots in, tool calls out. The app implements it over
// the model registry's feature check; nil means no deployment support, so any
// configured browser model is refused rather than discovered broken at the
// first screenshot.
type BrowserModelChecker interface {
	SupportsBrowserModel(model string) bool
}

// NewAgents builds the agent use-cases. converger, status, and browserModels
// may be nil in a deployment with no managed capabilities to converge, report,
// or drive a browser with. models is required: an agent's model is refused at
// the write when no registered driver can run it, and a service that could not
// perform that check would accept every model — fail-open on exactly the
// dependency whose absence should fail the boot. Like a registry registered
// with a nil driver, a missing checker is a composition-root wiring bug. policy
// may be nil in wiring with no model policies.
func NewAgents(store *storage.Store, converger AgentConverger, status CapabilityStatusReader, models ModelChecker, browserModels BrowserModelChecker, policy ModelPolicyChecker) *Agents {
	if models == nil {
		panic("service: NewAgents requires a ModelChecker")
	}
	return &Agents{store: store, converger: converger, status: status, models: models, browserModels: browserModels, policy: policy}
}

// NewAgent is a request to create an agent.
type NewAgent struct {
	// ID reserves the agent's id so a retried create converges on one agent.
	// Empty mints a fresh id; a taken id fails with storage.ErrAlreadyExists.
	ID               string
	Name             string
	Model            string
	Instructions     string
	Capabilities     []string
	CapabilityConfig map[string]AgentCapabilityConfig
	Metadata         map[string]string
	Kind             string
	Visibility       string
	ManagedBy        string
}

// CreateAgent creates an agent for the caller's organization and mode, then
// converges its managed capabilities. A convergence failure never fails the
// create — it surfaces in the capability status on a later read. A model no
// registered driver serves is refused here, before any revision is persisted:
// the agent is the unit a mandate pins, so an unrunnable model must be caught
// where it is written, not on the first mandate that tries to wake under it.
func (s *Agents) CreateAgent(ctx context.Context, orgID, mode string, n NewAgent) (storage.Agent, error) {
	if n.Kind == "" {
		n.Kind = "reusable"
	}
	if n.Visibility == "" {
		n.Visibility = "directory"
	}
	if n.ManagedBy == "" {
		n.ManagedBy = "user"
	}
	if !validAgentClassification(n.Kind, n.Visibility, n.ManagedBy) {
		return storage.Agent{}, ErrInvalidAgentClassification
	}
	if !s.models.Supports(n.Model) {
		return storage.Agent{}, ErrModelUnsupported
	}
	if err := s.checkModelPolicy(ctx, orgID, n.Model); err != nil {
		return storage.Agent{}, err
	}
	if err := s.validateCapabilityConfig(n.Capabilities, n.CapabilityConfig); err != nil {
		return storage.Agent{}, err
	}
	raw, err := marshalMetadata(n.Metadata)
	if err != nil {
		return storage.Agent{}, err
	}
	caps := n.Capabilities
	if caps == nil {
		caps = []string{}
	}
	configJSON, err := marshalCapabilityConfig(n.CapabilityConfig)
	if err != nil {
		return storage.Agent{}, err
	}
	agent, err := s.store.CreateAgent(ctx, storage.NewAgent{
		ID: n.ID, OrgID: orgID, Mode: mode, Name: n.Name, Model: n.Model,
		Instructions: n.Instructions, Capabilities: caps, CapabilityConfig: configJSON, Metadata: raw,
		Kind: n.Kind, Visibility: n.Visibility, ManagedBy: n.ManagedBy,
	})
	if err != nil {
		return storage.Agent{}, err
	}
	s.converge(ctx, orgID, mode, agent.ID, agent.Capabilities, agent.CapabilityConfig)
	return agent, nil
}

// Agent reads one agent within the caller's organization and mode.
func (s *Agents) Agent(ctx context.Context, orgID, mode, id string) (storage.Agent, error) {
	return s.store.GetAgent(ctx, id, orgID, mode)
}

// AgentUpdate is the set of agent fields a caller may change. A nil field is
// left untouched. Changing a pinned field cuts a new revision.
type AgentUpdate struct {
	Name             *string
	Model            *string
	Instructions     *string
	Capabilities     *[]string
	CapabilityConfig *map[string]AgentCapabilityConfig
	Status           *string
	Metadata         map[string]string
}

// UpdateAgent applies a partial update, then converges. Convergence failure does
// not fail the write.
func (s *Agents) UpdateAgent(ctx context.Context, orgID, mode, id string, u AgentUpdate) (storage.Agent, error) {
	current, err := s.store.GetAgent(ctx, id, orgID, mode)
	if err != nil {
		return storage.Agent{}, err
	}
	if current.ManagedBy == "composer" {
		return storage.Agent{}, ErrManagedAgentImmutable
	}
	if u.Model != nil && !s.models.Supports(*u.Model) {
		return storage.Agent{}, ErrModelUnsupported
	}
	// Only a model change is checked: an agent written before the policy
	// tightened stays editable, and the call path refuses its model instead.
	if u.Model != nil {
		if err := s.checkModelPolicy(ctx, orgID, *u.Model); err != nil {
			return storage.Agent{}, err
		}
	}
	patch := storage.AgentPatch{
		Name: u.Name, Model: u.Model, Instructions: u.Instructions,
		Capabilities: u.Capabilities, Status: u.Status,
	}
	if u.Metadata != nil {
		raw, err := marshalMetadata(u.Metadata)
		if err != nil {
			return storage.Agent{}, err
		}
		patch.Metadata = raw
	}
	if u.CapabilityConfig != nil {
		// Validate against the capabilities in force after this update: the patched
		// set when supplied, else the agent's current set.
		caps, err := s.effectiveCapabilities(ctx, orgID, mode, id, u.Capabilities)
		if err != nil {
			return storage.Agent{}, err
		}
		if err := s.validateCapabilityConfig(caps, *u.CapabilityConfig); err != nil {
			return storage.Agent{}, err
		}
		configJSON, err := marshalCapabilityConfig(*u.CapabilityConfig)
		if err != nil {
			return storage.Agent{}, err
		}
		patch.CapabilityConfig = configJSON
	}
	agent, err := s.store.UpdateAgent(ctx, id, orgID, mode, patch)
	if err != nil {
		return storage.Agent{}, err
	}
	s.converge(ctx, orgID, mode, agent.ID, agent.Capabilities, agent.CapabilityConfig)
	return agent, nil
}

// CapabilityStatuses computes an agent's per-capability readiness for the
// response, or nil when no reader is configured.
func (s *Agents) CapabilityStatuses(ctx context.Context, orgID, mode string, agent storage.Agent) (map[string]CapabilityReadiness, error) {
	if s.status == nil {
		return nil, nil
	}
	return s.status.CapabilityStatuses(ctx, orgID, mode, agent.ID, agent.Capabilities)
}

// converge triggers managed-capability convergence, swallowing errors: the
// agent write already succeeded, and the durable sweep plus the next read's
// status are the backstop. A nil converger (no managed provider) is a no-op.
func (s *Agents) converge(ctx context.Context, orgID, mode, agentID string, capabilities []string, configJSON []byte) {
	if s.converger == nil {
		return
	}
	_ = s.converger.ConvergeAgent(ctx, orgID, mode, agentID, capabilities, configJSON)
}

// effectiveCapabilities returns the capability set a config must be a subset of:
// the patch's when it supplies one, else the agent's current set.
func (s *Agents) effectiveCapabilities(ctx context.Context, orgID, mode, id string, patched *[]string) ([]string, error) {
	if patched != nil {
		return *patched, nil
	}
	agent, err := s.store.GetAgent(ctx, id, orgID, mode)
	if err != nil {
		return nil, err
	}
	return agent.Capabilities, nil
}

// AgentPage is one page of agents plus whether more follow and the resume cursor.
type AgentPage struct {
	Agents     []storage.Agent
	HasMore    bool
	NextCursor string
}

// ListAgents returns a page of agents newest first.
func (s *Agents) ListAgents(ctx context.Context, orgID, mode string, limit int, after string) (AgentPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return AgentPage{}, err
	}
	rows, err := s.store.ListAgents(ctx, orgID, mode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return AgentPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(a storage.Agent) (time.Time, string) {
		return a.CreatedAt, a.ID
	})
	return AgentPage{Agents: page, HasMore: hasMore, NextCursor: next}, nil
}

// validateCapabilityConfig enforces that every configured capability is one the
// agent actually possesses (config is settings for members, never a grant), and
// that a configured browser model is one this deployment's registry can drive
// with vision and tool use — refused at the write, never discovered broken at
// the run's first screenshot.
func (s *Agents) validateCapabilityConfig(capabilities []string, config map[string]AgentCapabilityConfig) error {
	if len(config) == 0 {
		return nil
	}
	// Config keys are capability families ("phone", "browser") while agents
	// declare dotted actions ("phone.call"), so possession of any action in a
	// family is what makes that family configurable.
	have := make(map[string]struct{}, 2*len(capabilities))
	for _, c := range capabilities {
		have[c] = struct{}{}
		if family, _, ok := strings.Cut(c, "."); ok {
			have[family] = struct{}{}
		}
	}
	for name, cfg := range config {
		if _, ok := have[name]; !ok {
			return fmt.Errorf("%w: capability_config names %q, which is not in capabilities", ErrInvalidCapabilityConfig, name)
		}
		if cfg.Model == "" {
			continue
		}
		if name != "browser" {
			return fmt.Errorf("%w: model is not configurable for %q", ErrInvalidCapabilityConfig, name)
		}
		if s.browserModels == nil || !s.browserModels.SupportsBrowserModel(cfg.Model) {
			return fmt.Errorf("%w: browser model %q is not supported", ErrInvalidCapabilityConfig, cfg.Model)
		}
	}
	return nil
}

// ErrInvalidCapabilityConfig marks a capability_config that names a capability
// the agent does not possess or configures a value the deployment cannot honor.
var ErrInvalidCapabilityConfig = errors.New("service: invalid capability_config")

var (
	ErrInvalidAgentClassification = errors.New("service: invalid agent classification")
	ErrManagedAgentImmutable      = errors.New("service: composer-managed agents are immutable")
)

// ErrModelNotAllowed marks a model the workspace's model policy excludes.
var ErrModelNotAllowed = errors.New("service: model not allowed by the workspace policy")

func (s *Agents) checkModelPolicy(ctx context.Context, orgID, model string) error {
	if s.policy == nil {
		return nil
	}
	allowed, err := s.policy.ModelAllowed(ctx, orgID, model)
	if err != nil {
		return fmt.Errorf("service: read model policy: %w", err)
	}
	if !allowed {
		return ErrModelNotAllowed
	}
	return nil
}

func validAgentClassification(kind, visibility, managedBy string) bool {
	return kind == "reusable" && visibility == "directory" && managedBy == "user" ||
		kind == "adhoc" && visibility == "hidden" && managedBy == "composer"
}

// marshalCapabilityConfig renders the config map as JSON for storage. Go's JSON
// encoder emits map keys in sorted order, so an equal config compares byte-equal
// and does not cut a spurious revision. An empty map stores as '{}'.
func marshalCapabilityConfig(config map[string]AgentCapabilityConfig) ([]byte, error) {
	if len(config) == 0 {
		return []byte(`{}`), nil
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("service: marshal capability config: %w", err)
	}
	return raw, nil
}
