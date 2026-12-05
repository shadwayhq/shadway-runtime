package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

type PlanLimitError struct {
	Reason  string
	RetryAt time.Time
}

func (e *PlanLimitError) Error() string { return "plan limit: " + e.Reason }

type PlanEntitlement struct {
	Version            string
	Plan               billingplan.Name
	EffectiveAt        time.Time
	Limits             billingplan.Limits
	SandboxOwnerHash   *string
	SandboxActivatedAt *time.Time
}

// ActivateSandboxPlan binds an organization's first Sandbox enrollment to the
// verified owner's permanent promotional anchor. The caller must provide a
// verified human identity, never a machine key or model-authored value.
func (s *Store) ActivateSandboxPlan(ctx context.Context, orgID, verifiedOwnerID string) (PlanEntitlement, error) {
	var result PlanEntitlement
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		var err error
		result, err = activateSandboxPlanInTx(ctx, q, orgID, verifiedOwnerID)
		return err
	})
	return result, err
}

// activateSandboxPlanInTx is ActivateSandboxPlan inside a caller's
// transaction, so admission can create a workspace and its plan atomically.
func activateSandboxPlanInTx(ctx context.Context, q *sqlcgen.Queries, orgID, verifiedOwnerID string) (PlanEntitlement, error) {
	if orgID == "" || verifiedOwnerID == "" {
		return PlanEntitlement{}, errors.New("storage: organization and verified owner required")
	}
	owner := sandboxOwnerHash(verifiedOwnerID)
	activationPayload, err := json.Marshal(struct {
		Owner string `json:"owner_hash"`
	}{Owner: owner})
	if err != nil {
		return PlanEntitlement{}, err
	}
	limits, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		return PlanEntitlement{}, err
	}
	payload, err := json.Marshal(limits)
	if err != nil {
		return PlanEntitlement{}, err
	}
	var result PlanEntitlement
	err = func() error {
		if _, err := q.GetOrganization(ctx, orgID); err != nil {
			return fmt.Errorf("get sandbox organization: %w", err)
		}
		if err := q.LockPlanOrganization(ctx, orgID); err != nil {
			return err
		}
		current, err := q.GetEffectivePlan(ctx, orgID)
		if err == nil {
			if current.SandboxOwnerHash == nil || *current.SandboxOwnerHash != owner {
				return errors.New("storage: existing plan belongs to another Sandbox owner or has no owner binding")
			}
			if current.Plan != string(billingplan.Sandbox) {
				return errors.New("storage: paid plan requires a scheduled downgrade")
			}
			decoded, err := decodePlanLimits(current.Limits)
			if err != nil {
				return err
			}
			result = PlanEntitlement{Version: current.Version, Plan: billingplan.Sandbox, EffectiveAt: current.EffectiveAt, Limits: decoded, SandboxOwnerHash: current.SandboxOwnerHash, SandboxActivatedAt: current.SandboxActivatedAt}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// A future unbound revision would later supersede this activation and
		// erase its owner binding. It needs operator reconciliation first.
		if _, err := q.GetLatestPlan(ctx, orgID); err == nil {
			return errors.New("storage: scheduled plan requires Sandbox owner review")
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		activation, err := sandboxActivationInTx(ctx, q, owner, activationPayload)
		if err != nil {
			return err
		}
		at, err := q.AdmissionDatabaseTime(ctx)
		if err != nil {
			return err
		}
		version := ids.New("plan")
		if err := q.InsertOwnerSandboxPlan(ctx, sqlcgen.InsertOwnerSandboxPlanParams{
			Version: version, OrgID: orgID, EffectiveAt: at, Limits: payload,
			SandboxOwnerHash: &owner, SandboxActivatedAt: &activation,
		}); err != nil {
			return err
		}
		result = PlanEntitlement{Version: version, Plan: billingplan.Sandbox, EffectiveAt: at, Limits: limits, SandboxOwnerHash: &owner, SandboxActivatedAt: &activation}
		return nil
	}()
	return result, err
}

// PlanlessOrganization is an organization with no plan revision at all.
// OwnerUserID is its earliest Clerk member, the verified owner a Sandbox
// activation binds; it is empty for an organization with no Clerk member,
// such as one created by bootstrap-org.
type PlanlessOrganization struct {
	OrgID       string
	OwnerUserID string
}

// ListPlanlessOrganizations returns every organization that predates
// admission-time plan activation, for the operator backfill.
func (s *Store) ListPlanlessOrganizations(ctx context.Context) ([]PlanlessOrganization, error) {
	rows, err := s.pool.Query(ctx, `select o.id, coalesce((select u.external_user_id from federated_users u
 where u.provider='clerk' and u.organization_id=o.id order by u.created_at limit 1),'')
from organizations o
where not exists (select 1 from plan_entitlements p where p.org_id=o.id)
order by o.created_at, o.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlanlessOrganization
	for rows.Next() {
		var org PlanlessOrganization
		if err := rows.Scan(&org.OrgID, &org.OwnerUserID); err != nil {
			return nil, err
		}
		out = append(out, org)
	}
	return out, rows.Err()
}

// publishStandardPlanInTx publishes a non-Sandbox standard plan effective now.
// Sandbox needs its owner anchor and goes through activateSandboxPlanInTx.
func publishStandardPlanInTx(ctx context.Context, q *sqlcgen.Queries, orgID string, plan billingplan.Name) error {
	if plan == billingplan.Sandbox {
		return errors.New("storage: Sandbox requires a verified owner")
	}
	limits, err := billingplan.Standard(plan)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(limits)
	if err != nil {
		return err
	}
	if err := q.LockPlanOrganization(ctx, orgID); err != nil {
		return err
	}
	at, err := q.AdmissionDatabaseTime(ctx)
	if err != nil {
		return err
	}
	return q.InsertPlanEntitlement(ctx, sqlcgen.InsertPlanEntitlementParams{Version: ids.New("plan"), OrgID: orgID, Plan: string(plan), EffectiveAt: at, Limits: payload})
}

// PublishStandardPlan is for confirmed provisioning or an authorized operator.
// It does not confirm payment, grant allowances, or activate customer billing.
func (s *Store) PublishStandardPlan(ctx context.Context, orgID, version string, plan billingplan.Name, effectiveAt time.Time) error {
	limits, err := billingplan.Standard(plan)
	if err != nil {
		return err
	}
	if version == "" || effectiveAt.IsZero() {
		return errors.New("storage: plan version and effective time required")
	}
	payload, err := json.Marshal(limits)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockPlanOrganization(ctx, orgID); err != nil {
			return err
		}
		return q.InsertPlanEntitlement(ctx, sqlcgen.InsertPlanEntitlementParams{Version: version, OrgID: orgID, Plan: string(plan), EffectiveAt: effectiveAt, Limits: payload})
	})
}

func (s *Store) GetPlanEntitlement(ctx context.Context, orgID string) (PlanEntitlement, error) {
	row, err := s.q.GetEffectivePlan(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanEntitlement{}, ErrNotFound
	}
	if err != nil {
		return PlanEntitlement{}, err
	}
	limits, err := decodePlanLimits(row.Limits)
	if err != nil {
		return PlanEntitlement{}, err
	}
	return PlanEntitlement{Version: row.Version, Plan: billingplan.Name(row.Plan), EffectiveAt: row.EffectiveAt, Limits: limits, SandboxOwnerHash: row.SandboxOwnerHash, SandboxActivatedAt: row.SandboxActivatedAt}, nil
}

// SumSandboxMeters returns the units recorded for each meter in [start, end)
// across every Sandbox organization of the verified owner. It reads the same
// pooled ceiling admission enforces, but takes no owner lock and ignores
// outstanding intents: it serves a display, not an admission decision.
func (s *Store) SumSandboxMeters(ctx context.Context, ownerHash string, start, end time.Time, meters ...string) (map[string]int64, error) {
	used := make(map[string]int64, len(meters))
	for _, meter := range meters {
		units, err := s.q.SumSandboxMeter(ctx, sqlcgen.SumSandboxMeterParams{OwnerHash: ownerHash, Meter: meter, PeriodStart: start, PeriodEnd: end})
		if err != nil {
			return nil, fmt.Errorf("sum sandbox meter %q: %w", meter, err)
		}
		used[meter] = units
	}
	return used, nil
}

func decodePlanLimits(payload []byte) (billingplan.Limits, error) {
	var limits billingplan.Limits
	if err := json.Unmarshal(payload, &limits); err != nil {
		return limits, fmt.Errorf("storage: decode plan: %w", err)
	}
	if limits.OpenMandates < 1 || limits.CreationsPerDay < 1 || limits.ExecutionSlots < 1 || limits.MaxLifetimeSeconds < 0 || limits.MaxLifetimeSeconds > 315360000 {
		return limits, errors.New("storage: invalid operational plan limits")
	}
	return limits, nil
}

func checkPlanCreation(ctx context.Context, q *sqlcgen.Queries, n NewMandate) error {
	if err := q.LockPlanOrganization(ctx, n.OrgID); err != nil {
		return err
	}
	if n.Mode == "live" {
		blocked, err := q.GetBillingUsageBlocked(ctx, n.OrgID)
		if err != nil {
			return err
		}
		if blocked {
			return &PlanLimitError{Reason: "billing_blocked"}
		}
	}
	row, err := q.GetEffectivePlan(ctx, n.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} // Existing beta organizations retain their prior admission policy.
	if err != nil {
		return err
	}
	limits, err := decodePlanLimits(row.Limits)
	if err != nil {
		return err
	}
	usage, err := q.GetPlanCreationUsage(ctx, n.OrgID)
	if err != nil {
		return err
	}
	if usage.OpenMandates >= limits.OpenMandates {
		return &PlanLimitError{Reason: "open_mandates"}
	}
	if usage.CreatedToday >= limits.CreationsPerDay {
		return &PlanLimitError{Reason: "mandate_creations_per_day", RetryAt: billingplan.DayStart(usage.CheckedAt).Add(24 * time.Hour)}
	}
	if limits.MaxLifetimeSeconds > 0 {
		ceiling := usage.CheckedAt.Add(time.Duration(limits.MaxLifetimeSeconds) * time.Second)
		if n.ExpiresAt == nil || n.ExpiresAt.After(ceiling) {
			return &PlanLimitError{Reason: "mandate_lifetime"}
		}
	}
	return nil
}

// PublishPlan records plan as the organization's operational limits from
// effectiveAt, which may be in the future for a downgrade at period end.
// version is the caller's idempotency key: republishing it is a no-op. A
// Sandbox revision binds the verified owner's promotional anchor, so an
// organization that reaches Sandbox by downgrading shares the same owner-wide
// quotas as one that started there.
func (s *Store) PublishPlan(ctx context.Context, orgID, version string, plan billingplan.Name, effectiveAt time.Time, verifiedOwnerID string) error {
	if orgID == "" || version == "" || effectiveAt.IsZero() {
		return errors.New("storage: organization, plan version and effective time required")
	}
	limits, err := billingplan.Standard(plan)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(limits)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockPlanOrganization(ctx, orgID); err != nil {
			return err
		}
		exists, err := q.PlanVersionExists(ctx, version)
		if err != nil || exists {
			return err
		}
		if plan != billingplan.Sandbox {
			return q.InsertPlanEntitlement(ctx, sqlcgen.InsertPlanEntitlementParams{
				Version: version, OrgID: orgID, Plan: string(plan), EffectiveAt: effectiveAt, Limits: payload,
			})
		}
		if verifiedOwnerID == "" {
			return errors.New("storage: Sandbox requires a verified owner")
		}
		owner := sandboxOwnerHash(verifiedOwnerID)
		if err := q.LockSandboxOwner(ctx, owner); err != nil {
			return err
		}
		anchor, err := sandboxAnchorInTx(ctx, q, owner, orgID)
		if err != nil {
			return err
		}
		return q.InsertOwnerSandboxPlan(ctx, sqlcgen.InsertOwnerSandboxPlanParams{
			Version: version, OrgID: orgID, EffectiveAt: effectiveAt, Limits: payload,
			SandboxOwnerHash: &owner, SandboxActivatedAt: &anchor.activation,
		})
	})
}

// GetScheduledPlan returns a plan revision that takes effect in the future,
// or ErrNotFound when none is scheduled.
func (s *Store) GetScheduledPlan(ctx context.Context, orgID string) (PlanEntitlement, error) {
	row, err := s.q.GetLatestPlan(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanEntitlement{}, ErrNotFound
	}
	if err != nil {
		return PlanEntitlement{}, err
	}
	if !row.EffectiveAt.After(time.Now()) {
		return PlanEntitlement{}, ErrNotFound
	}
	return PlanEntitlement{Version: row.Version, Plan: billingplan.Name(row.Plan), EffectiveAt: row.EffectiveAt}, nil
}
