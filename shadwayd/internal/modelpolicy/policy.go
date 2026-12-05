// Package modelpolicy owns a workspace's model policy: which catalog models its
// agents may use, the default model for new work, and whether Shadway's managed
// keys may pay for calls. It also answers the Models page's catalog view, since
// "can this workspace use this model right now" depends on the policy, the
// workspace's own keys and the deployment's managed keys together.
package modelpolicy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelcatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// MaxAllowedModels bounds an allowlist. It matches the table's check.
const MaxAllowedModels = 100

// Credentials a catalog model's calls would use right now.
const (
	CredentialCustomer    = "customer"
	CredentialShadway     = "shadway"
	CredentialUnavailable = "unavailable"
)

// ErrPermission refuses a policy change by anyone but a human billing admin.
var ErrPermission = errors.New("model policy: authorized human required")

// InputError is an invalid policy. Param names the offending field and Message
// is safe to show the admin.
type InputError struct {
	Param   string
	Message string
}

func (e *InputError) Error() string { return "model policy: " + e.Param + ": " + e.Message }

// Policy is a workspace's model policy. The zero value is the default a
// workspace has before an admin saves one.
type Policy struct {
	// DefaultModel is the catalog id new work uses; nil defers to the
	// deployment's default.
	DefaultModel *string
	// AllowedModels restricts agents to these catalog ids; nil allows every
	// model, including ones outside the catalog.
	AllowedModels []string
	// CustomerKeysOnly forbids Shadway's managed keys for this workspace.
	CustomerKeysOnly bool
	// UpdatedAt is nil until an admin saves a policy.
	UpdatedAt *time.Time
}

// Allows reports whether the policy permits a provider-qualified model id.
func (p Policy) Allows(model string) bool {
	return p.AllowedModels == nil || slices.Contains(p.AllowedModels, model)
}

// Actor is who is changing the policy.
type Actor struct {
	OrgID     string
	UserID    string
	CanManage bool
}

// Model is one catalog entry as this workspace sees it.
type Model struct {
	Catalog modelcatalog.Model
	// Managed is true when the deployment has its own key for the vendor.
	Managed    bool
	Allowed    bool
	Default    bool
	Credential string
}

// Store is the persistence the service reads and writes.
type Store interface {
	ModelPolicy(ctx context.Context, orgID string) (storage.ModelPolicy, error)
	PutModelPolicy(ctx context.Context, orgID, updatedBy string, p storage.ModelPolicy) (storage.ModelPolicy, error)
	ModelConnection(ctx context.Context, orgID, vendor string) (storage.ModelConnection, error)
	ListModelConnections(ctx context.Context, orgID string) ([]sqlcgen.ListModelConnectionsRow, error)
}

// Config wires a Service.
type Config struct {
	Store   Store
	Catalog *modelcatalog.Catalog
	// ManagedVendors are the vendors this deployment holds its own key for.
	ManagedVendors []string
}

// Service reads, changes and enforces model policies.
type Service struct {
	store   Store
	catalog *modelcatalog.Catalog
	managed map[string]bool
}

// New builds the service. Both the store and the catalog are required: a
// policy service that cannot see either would fail open.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Catalog == nil {
		return nil, errors.New("model policy: store and catalog required")
	}
	managed := make(map[string]bool, len(cfg.ManagedVendors))
	for _, vendor := range cfg.ManagedVendors {
		managed[vendor] = true
	}
	return &Service{store: cfg.Store, catalog: cfg.Catalog, managed: managed}, nil
}

// Policy returns the organization's policy, or the default when it never saved
// one.
func (s *Service) Policy(ctx context.Context, orgID string) (Policy, error) {
	stored, err := s.store.ModelPolicy(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return Policy{}, nil
	}
	if err != nil {
		return Policy{}, fmt.Errorf("model policy: read: %w", err)
	}
	return fromStorage(stored), nil
}

// Update validates and replaces the organization's policy.
func (s *Service) Update(ctx context.Context, actor Actor, p Policy) (Policy, error) {
	if actor.OrgID == "" || actor.UserID == "" || !actor.CanManage {
		return Policy{}, ErrPermission
	}
	if err := s.validate(p); err != nil {
		return Policy{}, err
	}
	stored, err := s.store.PutModelPolicy(ctx, actor.OrgID, actor.UserID, storage.ModelPolicy{
		DefaultModel: p.DefaultModel, AllowedModels: slices.Clone(p.AllowedModels), CustomerKeysOnly: p.CustomerKeysOnly,
	})
	if err != nil {
		return Policy{}, fmt.Errorf("model policy: write: %w", err)
	}
	return fromStorage(stored), nil
}

// ModelAllowed reports whether the organization's policy permits a
// provider-qualified model id. The agent write path calls it.
func (s *Service) ModelAllowed(ctx context.Context, orgID, model string) (bool, error) {
	p, err := s.Policy(ctx, orgID)
	if err != nil {
		return false, err
	}
	return p.Allows(model), nil
}

// Models returns the catalog as the organization sees it.
func (s *Service) Models(ctx context.Context, orgID string) ([]Model, error) {
	p, err := s.Policy(ctx, orgID)
	if err != nil {
		return nil, err
	}
	connections, err := s.store.ListModelConnections(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("model policy: list connections: %w", err)
	}
	active := make(map[string]bool, len(connections))
	for _, c := range connections {
		if c.Status == "active" {
			active[c.Vendor] = true
		}
	}
	entries := s.catalog.Models()
	out := make([]Model, 0, len(entries))
	for _, entry := range entries {
		managed := s.managed[entry.Vendor]
		out = append(out, Model{
			Catalog:    entry,
			Managed:    managed,
			Allowed:    p.Allows(entry.ID),
			Default:    p.DefaultModel != nil && *p.DefaultModel == entry.ID,
			Credential: Credential(active[entry.Vendor], managed, p.CustomerKeysOnly),
		})
	}
	return out, nil
}

// Credential is who would pay for a call right now. A workspace's own key
// always wins, matching credential selection on the call path; without one,
// Shadway pays only when it holds a key and the workspace has not opted out.
func Credential(customerKey, managed, customerKeysOnly bool) string {
	switch {
	case customerKey:
		return CredentialCustomer
	case managed && !customerKeysOnly:
		return CredentialShadway
	default:
		return CredentialUnavailable
	}
}

// Check is the per-call policy decision for [modeldriver.EnforcePolicy].
//
// It does an uncached tenant lookup on every call, for the same reason
// modelconnections.Select does: a policy an admin just tightened must hold on
// the very next call, on every instance, with no cache to invalidate. The cost
// is one primary-key read, plus one for customer-keys-only workspaces. A failed
// lookup refuses the call; it is classified transient so the task's own
// backoff retries it rather than giving up on a database blip.
func (s *Service) Check(ctx context.Context, vendor, model string) (modeldriver.PolicyDecision, error) {
	// Platform-internal calls run on Shadway's behalf, not a workspace's.
	if admission.IsInternalCall(ctx) {
		return modeldriver.PolicyDecision{}, nil
	}
	identity, ok := admission.IdentityFrom(ctx)
	if !ok || identity.OrgID == "" {
		// A call with no tenant is a wiring bug a retry cannot fix.
		return modeldriver.PolicyDecision{}, modeldriver.NewError("model_policy", modeldriver.ClassUnknown, 0, "model_policy_unavailable", "The model call has no workspace.", nil)
	}
	p, err := s.Policy(ctx, identity.OrgID)
	if err != nil {
		return modeldriver.PolicyDecision{}, lookupError(err)
	}
	if !p.Allows(vendor + "/" + model) {
		return modeldriver.PolicyDecision{}, modeldriver.NewPolicyError(modeldriver.CodeModelNotAllowed)
	}
	decision := modeldriver.PolicyDecision{CustomerOnly: p.CustomerKeysOnly}
	if p.AllowedModels != nil {
		decision.Allows = func(m string) bool { return p.Allows(vendor + "/" + m) }
	}
	if !p.CustomerKeysOnly {
		return decision, nil
	}
	connection, err := s.store.ModelConnection(ctx, identity.OrgID, vendor)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && connection.Status != "active") {
		return modeldriver.PolicyDecision{}, modeldriver.NewPolicyError(modeldriver.CodeCustomerKeyRequired)
	}
	if err != nil {
		return modeldriver.PolicyDecision{}, lookupError(err)
	}
	return decision, nil
}

func (s *Service) validate(p Policy) error {
	if p.AllowedModels != nil {
		if len(p.AllowedModels) == 0 {
			return &InputError{Param: "allowed_models", Message: "allowed_models must list at least one model. Use null to allow every model."}
		}
		if len(p.AllowedModels) > MaxAllowedModels {
			return &InputError{Param: "allowed_models", Message: fmt.Sprintf("allowed_models can list at most %d models.", MaxAllowedModels)}
		}
		seen := make(map[string]bool, len(p.AllowedModels))
		for _, id := range p.AllowedModels {
			if !s.catalog.Contains(id) {
				return &InputError{Param: "allowed_models", Message: fmt.Sprintf("allowed_models contains %q, which isn't a model in the catalog.", id)}
			}
			if seen[id] {
				return &InputError{Param: "allowed_models", Message: fmt.Sprintf("allowed_models lists %q more than once.", id)}
			}
			seen[id] = true
		}
	}
	if p.DefaultModel != nil {
		id := *p.DefaultModel
		if !s.catalog.Contains(id) {
			return &InputError{Param: "default_model", Message: fmt.Sprintf("default_model %q isn't a model in the catalog.", id)}
		}
		if !p.Allows(id) {
			return &InputError{Param: "default_model", Message: fmt.Sprintf("default_model %q must also be in allowed_models.", id)}
		}
	}
	return nil
}

func fromStorage(p storage.ModelPolicy) Policy {
	updated := p.UpdatedAt
	return Policy{DefaultModel: p.DefaultModel, AllowedModels: p.AllowedModels, CustomerKeysOnly: p.CustomerKeysOnly, UpdatedAt: &updated}
}

func lookupError(cause error) error {
	return modeldriver.NewError("model_policy", modeldriver.ClassTransient, 0, "model_policy_unavailable", "The workspace's model policy could not be read.", cause)
}
