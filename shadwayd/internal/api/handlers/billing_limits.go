package handlers

import (
	"context"
	"errors"
	"maps"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) GetBillingLimits(ctx context.Context, _ gen.GetBillingLimitsRequestObject) (gen.GetBillingLimitsResponseObject, error) {
	actor, err := s.billingActor(ctx)
	if err != nil {
		return nil, err
	}
	if s.billingLimits == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Billing limits are not configured.")
	}
	view, err := s.billingLimits.Read(ctx, actor)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "No active billing plan is available.")
	}
	if err != nil {
		return nil, apierror.Internal(err)
	}
	limits := view.Plan.Limits
	quotas := maps.Clone(limits.PeriodQuotas)
	if quotas == nil {
		quotas = map[string]int64{}
	}
	var usage *gen.BillingSandboxUsage
	if view.Usage != nil {
		usage = &gen.BillingSandboxUsage{
			Period: maps.Clone(view.Usage.Period),
			Daily:  gen.BillingSandboxDailyUsage{OutboundEmails: view.Usage.OutboundEmails},
		}
		if usage.Period == nil {
			usage.Period = map[string]int64{}
		}
	}
	return gen.GetBillingLimits200JSONResponse{
		Plan: gen.BillingLimitsPlan(view.Plan.Plan), Version: view.Plan.Version,
		EffectiveAt: view.Plan.EffectiveAt, DataAsOf: view.DataAsOf,
		SandboxPeriodStart: view.SandboxPeriodStart, SandboxPeriodEnd: view.SandboxPeriodEnd,
		DailyResetAt: view.DailyResetAt, Usage: usage,
		Limits: gen.BillingPlanLimits{
			ExecutionSlots: limits.ExecutionSlots, OpenMandates: limits.OpenMandates,
			CreationsPerDay: limits.CreationsPerDay, MaxLifetimeSeconds: limits.MaxLifetimeSeconds,
			RetentionDays: limits.RetentionDays, RequestsPerMinute: limits.RequestsPerMinute,
			BurstPerSecond: limits.BurstPerSecond, Users: limits.Users,
			CustomCapabilities: limits.CustomCapabilities, PermanentUsNumbers: limits.PermanentUSNumbers,
			Purchases: limits.Purchases, AutoTopup: limits.AutoTopup, Byok: limits.BYOK,
			BrowserSessionSeconds: limits.BrowserSessionSeconds, BrowserSessions: limits.BrowserSessions,
			PhoneCallSeconds: limits.PhoneCallSeconds, OutboundEmailsPerDay: limits.OutboundEmailsPerDay,
			PeriodQuotas: quotas,
		},
	}, nil
}
