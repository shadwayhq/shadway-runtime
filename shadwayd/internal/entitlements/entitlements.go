// Package entitlements is the billing-facing gate over capability execution:
// which paid add-ons a tenant holds, what quota each allows, and whether one
// concrete capability call may proceed. It sits between the public capability
// vocabulary and the provisioning layer — granting an add-on provisions its
// backing resources, ending one suspends them — and Check is the single
// question the execution path asks before any provider call.
//
// Add-on and plan definitions live here in code, not in the database: the beta
// administers entitlements manually through operator commands, and a code-owned
// catalog keeps the mapping from add-on to capability family and backing
// resource types reviewable in one place.
package entitlements

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Stable check-failure codes, as they appear in API errors and recorded
// execution results. They are contract vocabulary: never rename them.
const (
	CodeNotEnabled    = "capability_not_enabled"
	CodeQuotaExceeded = "quota_exceeded"
	CodeUnavailable   = "temporarily_unavailable"
	// CodePaymentRequired means the organization's billing balance is exhausted
	// or its last payment failed. It clears once Metronome or Stripe report the
	// account funded again; no Shadway-side action is needed.
	CodePaymentRequired = "payment_required"
)

// CheckError is a refused entitlement check. Code is one of the stable codes
// above; Retryable says whether the same call can succeed later without an
// administrative change (a suspended entitlement may be lifted; an absent one
// needs a grant).
type CheckError struct {
	Code      string
	Addon     string
	Retryable bool
}

func (e *CheckError) Error() string {
	return fmt.Sprintf("entitlements: %s (addon %s)", e.Code, e.Addon)
}

// Provisioning modes describe how an add-on's backing resources come into being.
//   - ModeSingletonAuto: one resource per type, provisioned on grant with no
//     input (a platform email sender, an SMS sender).
//   - ModeManualConnection: a resource that needs operator/customer input before
//     it can be created (a mailbox connection); granting only enables it.
//   - ModeExplicitMany: arbitrarily many resources per tenant, provisioned on
//     demand — not on grant — each keyed independently (phone numbers). A
//     singleton key would collapse a pool onto one row.
//   - ModeRuntimeEphemeral: no managed resource at all — the capability's
//     compute is an ephemeral vendor session that exists only while work is
//     happening (a browser session). Granting only enables execution; there is
//     nothing to provision, suspend, or release.
const (
	ModeSingletonAuto    = "singleton_auto"
	ModeManualConnection = "manual_connection"
	ModeExplicitMany     = "explicit_many"
	ModeRuntimeEphemeral = "runtime_ephemeral"
)

// Assignment scopes describe the lifetime a resource is pinned for.
//   - ScopeTask: a task pins one resource for its own run (email, mailbox).
//   - ScopeAgent: a resource is assigned to the agent and every task of that
//     agent inherits it, so the identity persists across the agent's tasks
//     (a phone number).
const (
	ScopeTask  = "task"
	ScopeAgent = "agent"
)

// Addon is one purchasable capability family. Its name doubles as the
// capability namespace it covers ("email" covers "email.send",
// "email.get_delivery", ...), and ResourceTypes are the managed resources it
// governs — the ones Suspend takes out of service when the add-on ends.
//
// ExecutionResourceType is the single resource type an execution of this
// add-on's capabilities runs against; the executor pins a task to one resource
// of that type — empty for a runtime-ephemeral add-on, whose executions need no
// pinned resource or credentials. ProvisioningMode governs whether granting the
// add-on provisions its backing resource. AssignmentScope governs whether the
// pin is per task or per agent. ResourceQuota caps how many resources an
// explicit-many add-on may hold (0 = unmetered). MaxConcurrentRuns caps a
// tenant's simultaneous runtime-ephemeral executions so one org cannot occupy
// the whole deployment's session capacity (0 = uncapped).
type Addon struct {
	Name                  string
	ResourceTypes         []string
	ExecutionResourceType string
	ProvisioningMode      string
	AssignmentScope       string
	ResourceQuota         int
	MaxConcurrentRuns     int
}

// Addons is the catalog of purchasable add-ons. "email" is the Resend-backed
// sending family; "mailbox" is the Composio-backed reading family; "phone" is
// the Retell/Telnyx-backed calling family (explicit-many numbers, agent-scoped).
var Addons = map[string]Addon{
	"email":   {Name: "email", ResourceTypes: []string{"email_sender"}, ExecutionResourceType: "email_sender", ProvisioningMode: ModeSingletonAuto, AssignmentScope: ScopeTask},
	"mailbox": {Name: "mailbox", ResourceTypes: []string{"email_inbox"}, ExecutionResourceType: "email_inbox", ProvisioningMode: ModeManualConnection, AssignmentScope: ScopeTask},
	"phone":   {Name: "phone", ResourceTypes: []string{"phone_number"}, ExecutionResourceType: "phone_number", ProvisioningMode: ModeExplicitMany, AssignmentScope: ScopeAgent, ResourceQuota: 25},
	"sms":     {Name: "sms", ResourceTypes: []string{"sms_sender"}, ExecutionResourceType: "sms_sender", ProvisioningMode: ModeSingletonAuto, AssignmentScope: ScopeTask},
	"browser": {Name: "browser", ProvisioningMode: ModeRuntimeEphemeral, AssignmentScope: ScopeTask, MaxConcurrentRuns: 4},
	// "research" is Exa-backed public-web search and retrieval. Like browser it
	// is runtime-ephemeral: an Exa call is compute, not a managed resource a
	// grant provisions, so granting only enables execution.
	"research": {Name: "research", ProvisioningMode: ModeRuntimeEphemeral, AssignmentScope: ScopeTask},
}

// Plans bundles add-ons under a purchasable name. The beta has one.
var Plans = map[string][]string{
	"beta-standard": {"email", "mailbox", "phone", "sms", "browser", "research"},
}

// Service owns entitlement lifecycle and the execution-time check.
type Service struct {
	store     *storage.Store
	resources *provisioning.Service
	clock     shadway.Clock
	log       *slog.Logger
}

// Deps are the service's collaborators.
type Deps struct {
	Store     *storage.Store
	Resources *provisioning.Service
	Clock     shadway.Clock
	Logger    *slog.Logger
}

// NewService builds the entitlements service.
func NewService(d Deps) *Service {
	return &Service{store: d.Store, resources: d.Resources, clock: d.Clock, log: d.Logger}
}

// ResourceOutcome reports what happened to one backing resource during an
// entitlement transition. Err is non-empty when the provisioning call failed —
// most commonly ErrNoProvisioner before provider bindings exist — which does
// not fail the entitlement change itself: the entitlement is the billing
// state, and resources converge on it through retries and the reconciler.
type ResourceOutcome struct {
	ResourceType string
	ResourceID   string
	Status       string
	Err          string
}

// Grant grants (or re-grants) one add-on and provisions its backing resources.
// The grant is idempotent: re-granting reactivates the same entitlement and
// re-drives any backing resource that is failed or suspended, so a grant is
// also the way to heal an add-on's resources.
func (s *Service) Grant(ctx context.Context, orgID, mode, addon, plan string, quotaUnits *int64) (storage.Entitlement, []ResourceOutcome, error) {
	if _, ok := Addons[addon]; !ok {
		return storage.Entitlement{}, nil, fmt.Errorf("entitlements: unknown addon %q", addon)
	}
	ent, err := s.store.GrantEntitlement(ctx, orgID, mode, addon, plan, quotaUnits)
	if err != nil {
		return storage.Entitlement{}, nil, err
	}
	outcomes := s.activateResources(ctx, orgID, mode, addon)
	return ent, outcomes, nil
}

// GrantPlan grants every add-on in a plan with the given per-add-on quota.
func (s *Service) GrantPlan(ctx context.Context, orgID, mode, plan string, quotaUnits *int64) ([]storage.Entitlement, []ResourceOutcome, error) {
	addons, ok := Plans[plan]
	if !ok {
		return nil, nil, fmt.Errorf("entitlements: unknown plan %q", plan)
	}
	ents := make([]storage.Entitlement, 0, len(addons))
	var outcomes []ResourceOutcome
	for _, addon := range addons {
		ent, out, err := s.Grant(ctx, orgID, mode, addon, plan, quotaUnits)
		if err != nil {
			return nil, nil, err
		}
		ents = append(ents, ent)
		outcomes = append(outcomes, out...)
	}
	return ents, outcomes, nil
}

// Suspend blocks an add-on retryably (a billing hold) and suspends its backing
// resources at the providers.
func (s *Service) Suspend(ctx context.Context, orgID, mode, addon string) (storage.Entitlement, []ResourceOutcome, error) {
	ent, err := s.store.SetEntitlementStatus(ctx, orgID, mode, addon, storage.EntitlementSuspended)
	if err != nil {
		return storage.Entitlement{}, nil, err
	}
	return ent, s.suspendResources(ctx, orgID, mode, addon), nil
}

// Resume lifts a suspension: the entitlement returns to active and suspended
// backing resources are repaired back into service.
func (s *Service) Resume(ctx context.Context, orgID, mode, addon string) (storage.Entitlement, []ResourceOutcome, error) {
	ent, err := s.store.SetEntitlementStatus(ctx, orgID, mode, addon, storage.EntitlementActive)
	if err != nil {
		return storage.Entitlement{}, nil, err
	}
	return ent, s.activateResources(ctx, orgID, mode, addon), nil
}

// End terminates an add-on. Execution is blocked immediately through Check;
// backing resources are suspended, NOT released — releasing (and losing a
// phone number or inbox address) is a separate, explicit operator decision
// through the resources commands.
func (s *Service) End(ctx context.Context, orgID, mode, addon string) (storage.Entitlement, []ResourceOutcome, error) {
	ent, err := s.store.SetEntitlementStatus(ctx, orgID, mode, addon, storage.EntitlementEnded)
	if err != nil {
		return storage.Entitlement{}, nil, err
	}
	return ent, s.suspendResources(ctx, orgID, mode, addon), nil
}

// Check answers whether one capability call may execute right now. It is the
// gate the execution path consults BEFORE resolving any managed resource or
// credential. The error, when non-nil, is a *CheckError carrying one of the
// stable codes.
func (s *Service) Check(ctx context.Context, orgID, mode, capability string) error {
	addon := addonOf(capability)
	if _, ok := Addons[addon]; !ok {
		return &CheckError{Code: CodeNotEnabled, Addon: addon}
	}
	ent, err := s.store.GetEntitlement(ctx, orgID, mode, addon)
	if errors.Is(err, storage.ErrNotFound) {
		return &CheckError{Code: CodeNotEnabled, Addon: addon}
	}
	if err != nil {
		// The gate cannot verify, so it cannot allow: an infrastructure fault
		// reads as temporarily unavailable, never as an open door.
		s.log.Error("entitlements: check read failed", "addon", addon, "err", err)
		return &CheckError{Code: CodeUnavailable, Addon: addon, Retryable: true}
	}
	switch ent.Status {
	case storage.EntitlementActive:
	case storage.EntitlementSuspended:
		return &CheckError{Code: CodeUnavailable, Addon: addon, Retryable: true}
	default:
		return &CheckError{Code: CodeNotEnabled, Addon: addon}
	}
	if ent.QuotaUnits == nil {
		return nil
	}
	used, err := s.store.SumUsageByAddonSince(ctx, orgID, mode, addon, monthStart(s.clock.Now()))
	if err != nil {
		s.log.Error("entitlements: quota read failed", "addon", addon, "err", err)
		return &CheckError{Code: CodeUnavailable, Addon: addon, Retryable: true}
	}
	if used >= *ent.QuotaUnits {
		return &CheckError{Code: CodeQuotaExceeded, Addon: addon}
	}
	return nil
}

// Entitled reports whether a tenant holds an add-on in active status, ignoring
// quota. It is the light check the capability-status reader uses to decide
// whether a managed capability is available at all (a quota-exhausted but active
// add-on is still "entitled" — the number is provisioned, execution is what the
// quota gates).
func (s *Service) Entitled(ctx context.Context, orgID, mode, addon string) bool {
	ent, err := s.store.GetEntitlement(ctx, orgID, mode, addon)
	return err == nil && ent.Status == storage.EntitlementActive
}

// AddonFor returns the add-on that governs a capability and whether one exists.
// The family is the namespace before the first dot, which is also the add-on
// name — "email.send" and "email" both resolve to the "email" add-on.
func AddonFor(capability string) (Addon, bool) {
	a, ok := Addons[addonOf(capability)]
	return a, ok
}

// QuotaWindowStart is the opening instant of the quota window now falls in. The
// executor passes it to the admission so recorded usage and outstanding
// reservations are summed over the same window Check meters against.
func QuotaWindowStart(now time.Time) time.Time { return monthStart(now) }

// Admit is the admission predicate the executor runs inside the effect-intent
// transaction, over the entitlement state locked there. It is the same policy
// Check enforces — absent or ended is not enabled, suspended is temporarily
// unavailable, quota is a hard ceiling — with one addition Check cannot make: it
// counts outstanding claimed and executed intents against quota alongside
// recorded usage, so two concurrent effects cannot both slip past a quota of one.
//
// Keeping the policy here, beside Check, is deliberate: the storage layer owns
// the atomic lock-read-record boundary, but what the locked state means is an
// entitlement decision, and the two must never drift.
func Admit(snap storage.EntitlementSnapshot) storage.AdmitDecision {
	if !snap.Found {
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeNotEnabled}
	}
	switch snap.Status {
	case storage.EntitlementActive:
	case storage.EntitlementSuspended:
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeUnavailable}
	default:
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeNotEnabled}
	}
	if snap.BillingBlocked {
		return storage.AdmitDecision{Admit: false, ErrorCode: CodePaymentRequired}
	}
	if snap.PlanQuotaUnavailable {
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeUnavailable}
	}
	if snap.PlanQuotaLimit != nil && snap.PlanQuotaUsed+snap.PlanQuotaOutstanding >= *snap.PlanQuotaLimit {
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeQuotaExceeded}
	}
	if snap.QuotaUnits != nil && snap.Used+snap.Outstanding >= *snap.QuotaUnits {
		return storage.AdmitDecision{Admit: false, ErrorCode: CodeQuotaExceeded}
	}
	return storage.AdmitDecision{Admit: true}
}

// Report is the operator's usage-versus-invoice view for one tenant scope: per
// add-on consumption against quota, and aggregated provider charges to check a
// provider invoice against.
type Report struct {
	Since        time.Time
	Entitlements []AddonUsage
	Costs        []storage.ProviderCostSummary
}

// AddonUsage pairs one entitlement with its consumption in the window.
type AddonUsage struct {
	Entitlement storage.Entitlement
	UsedUnits   int64
}

// Reconcile builds the report since the given time; zero means the start of
// the current UTC calendar month, matching the quota window.
func (s *Service) Reconcile(ctx context.Context, orgID, mode string, since time.Time) (Report, error) {
	if since.IsZero() {
		since = monthStart(s.clock.Now())
	}
	ents, err := s.store.ListEntitlements(ctx, orgID, mode)
	if err != nil {
		return Report{}, err
	}
	report := Report{Since: since, Entitlements: make([]AddonUsage, 0, len(ents))}
	for _, ent := range ents {
		used, err := s.store.SumUsageByAddonSince(ctx, orgID, mode, ent.Addon, since)
		if err != nil {
			return Report{}, err
		}
		report.Entitlements = append(report.Entitlements, AddonUsage{Entitlement: ent, UsedUnits: used})
	}
	report.Costs, err = s.store.SumProviderCostsSince(ctx, orgID, mode, since)
	if err != nil {
		return Report{}, err
	}
	return report, nil
}

// activateResources drives every backing resource of an add-on toward active:
// absent ones are provisioned (idempotently, keyed by add-on and type), and
// failed or suspended ones are repaired. Failures are reported, not fatal —
// see ResourceOutcome.
func (s *Service) activateResources(ctx context.Context, orgID, mode, addon string) []ResourceOutcome {
	def := Addons[addon]
	// Only a singleton-auto add-on provisions its resource on grant. A
	// manual-connection add-on (a mailbox) needs operator input first; an
	// explicit-many add-on (phone) provisions numbers on demand through the
	// converger, one per agent, never a singleton on grant — so both are skipped
	// here and their resources are driven elsewhere.
	if def.ProvisioningMode != ModeSingletonAuto {
		return nil
	}
	outcomes := make([]ResourceOutcome, 0, len(def.ResourceTypes))
	for _, rt := range def.ResourceTypes {
		row, err := s.resources.Provision(ctx, orgID, mode, provisioning.ProvisionSpec{
			ResourceType: rt, IdempotencyKey: resourceKey(addon, rt),
		})
		if err == nil && (row.Status == storage.ResourceFailed || row.Status == storage.ResourceSuspended) {
			row, err = s.resources.Repair(ctx, row.ID, orgID, mode)
		}
		outcomes = append(outcomes, outcomeOf(rt, row, err))
	}
	return outcomes
}

// suspendResources takes an add-on's active backing resources out of service.
func (s *Service) suspendResources(ctx context.Context, orgID, mode, addon string) []ResourceOutcome {
	def := Addons[addon]
	outcomes := make([]ResourceOutcome, 0, len(def.ResourceTypes))
	for _, rt := range def.ResourceTypes {
		rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
			ResourceTypes: []string{rt}, Statuses: []string{storage.ResourceActive},
		}, 100, nil, nil)
		if err != nil {
			outcomes = append(outcomes, ResourceOutcome{ResourceType: rt, Err: err.Error()})
			continue
		}
		for _, row := range rows {
			suspended, err := s.resources.Suspend(ctx, row.ID, orgID, mode)
			outcomes = append(outcomes, outcomeOf(rt, suspended, err))
		}
	}
	return outcomes
}

func outcomeOf(resourceType string, row storage.ManagedResource, err error) ResourceOutcome {
	out := ResourceOutcome{ResourceType: resourceType, ResourceID: row.ID, Status: row.Status}
	if err != nil {
		out.Err = err.Error()
	}
	return out
}

// resourceKey is the stable provisioning idempotency key for an add-on's
// backing resource, so a re-grant finds the resource the first grant made.
func resourceKey(addon, resourceType string) string {
	return "addon:" + addon + ":" + resourceType
}

// addonOf maps a capability name to its family: the namespace before the first
// dot, which is also the add-on name.
func addonOf(capability string) string {
	if i := strings.IndexByte(capability, '.'); i > 0 {
		return capability[:i]
	}
	return capability
}

// monthStart is the opening instant of now's UTC calendar month — the quota
// and default reporting window.
func monthStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}
