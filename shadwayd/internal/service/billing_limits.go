package service

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type BillingLimitsStore interface {
	GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error)
	SumSandboxMeters(ctx context.Context, ownerHash string, start, end time.Time, meters ...string) (map[string]int64, error)
}

// sandboxEmailMeter is the usage meter admission counts against
// OutboundEmailsPerDay. It is not a period quota, so it is read separately.
const sandboxEmailMeter = "email_sent_count"

var _ BillingLimitsStore = (*storage.Store)(nil)

type BillingLimits struct {
	store BillingLimitsStore
	clock shadway.Clock
}

type BillingLimitsView struct {
	Plan               storage.PlanEntitlement
	DataAsOf           time.Time
	SandboxPeriodStart *time.Time
	SandboxPeriodEnd   *time.Time
	DailyResetAt       *time.Time
	// Usage is set only for an owner-activated Sandbox plan. Paid plans are
	// metered by the billing provider, not by these pooled ceilings.
	Usage *SandboxUsage
}

// SandboxUsage counts completed measurements, pooled across the verified
// owner's Sandbox organizations. It excludes outstanding reservations, so it
// can trail what admission sees.
type SandboxUsage struct {
	Period         map[string]int64
	OutboundEmails int64
}

func NewBillingLimits(store BillingLimitsStore, clock shadway.Clock) (*BillingLimits, error) {
	if store == nil || clock == nil {
		return nil, errors.New("service: billing limits store and clock required")
	}
	return &BillingLimits{store: store, clock: clock}, nil
}

func (s *BillingLimits) Read(ctx context.Context, actor BillingActor) (BillingLimitsView, error) {
	if err := billingActorPermission(actor); err != nil {
		return BillingLimitsView{}, err
	}
	plan, err := s.store.GetPlanEntitlement(ctx, actor.OrgID)
	if err != nil {
		return BillingLimitsView{}, err
	}
	plan.Limits.PeriodQuotas = maps.Clone(plan.Limits.PeriodQuotas)
	now := s.clock.Now().UTC()
	view := BillingLimitsView{Plan: plan, DataAsOf: now}
	if plan.Plan != billingplan.Sandbox || plan.SandboxActivatedAt == nil {
		return view, nil
	}
	start, end, err := billingplan.SandboxPeriod(*plan.SandboxActivatedAt, now)
	if err != nil {
		return BillingLimitsView{}, err
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	daily := dayStart.Add(24 * time.Hour)
	view.SandboxPeriodStart, view.SandboxPeriodEnd, view.DailyResetAt = &start, &end, &daily
	if plan.SandboxOwnerHash == nil {
		return view, nil
	}
	// Report exactly the meters the plan limits, so every quota has a
	// matching used count and nothing else leaks into the view.
	meters := slices.Sorted(maps.Keys(plan.Limits.PeriodQuotas))
	period, err := s.store.SumSandboxMeters(ctx, *plan.SandboxOwnerHash, start, end, meters...)
	if err != nil {
		return BillingLimitsView{}, err
	}
	emails, err := s.store.SumSandboxMeters(ctx, *plan.SandboxOwnerHash, dayStart, daily, sandboxEmailMeter)
	if err != nil {
		return BillingLimitsView{}, err
	}
	view.Usage = &SandboxUsage{Period: period, OutboundEmails: emails[sandboxEmailMeter]}
	return view, nil
}
