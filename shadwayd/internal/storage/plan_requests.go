package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// AdmitPlanRequest applies organization-wide ceilings independently of request
// billing, API key, or execution mode. A rejected attempt consumes neither window.
// Only enrolled organizations have plan ceilings; operator policies still apply.
func (s *Store) AdmitPlanRequest(ctx context.Context, orgID string) (admission.Decision, error) {
	decision := admission.Decision{Verdict: admission.VerdictAllow}
	deferred := errors.New("plan request deferred")
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockPlanOrganization(ctx, orgID); err != nil {
			return err
		}
		plan, err := q.GetEffectivePlan(ctx, orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		limits, err := decodePlanLimits(plan.Limits)
		if err != nil {
			return err
		}
		if limits.RequestsPerMinute < 1 || limits.BurstPerSecond < 1 {
			return errors.New("storage: invalid plan request limits")
		}
		now, err := q.AdmissionDatabaseTime(ctx)
		if err != nil {
			return err
		}
		decision, err = admitPlanRequestWindows(ctx, q, orgID, plan.Version, limits, now)
		if err != nil {
			return err
		}
		if decision.Verdict == admission.VerdictDefer {
			return deferred
		}
		return nil
	})
	if errors.Is(err, deferred) {
		return decision, nil
	}
	return decision, err
}

func admitPlanRequestWindows(ctx context.Context, q *sqlcgen.Queries, orgID, version string, limits billingplan.Limits, now time.Time) (admission.Decision, error) {
	windows := []struct {
		kind     string
		duration time.Duration
		limit    int64
	}{
		{kind: "minute", duration: time.Minute, limit: limits.RequestsPerMinute},
		{kind: "second", duration: time.Second, limit: limits.BurstPerSecond},
	}
	for _, window := range windows {
		start := now.UTC().Truncate(window.duration)
		updated, err := q.AdmitRequestWindow(ctx, sqlcgen.AdmitRequestWindowParams{OrgID: orgID, WindowKind: window.kind, WindowStart: start, RequestLimit: window.limit})
		if err != nil {
			return admission.Decision{}, err
		}
		if updated == 0 {
			return admission.Decision{Verdict: admission.VerdictDefer, Code: admission.CodeRateLimited, Rule: "plan_api_" + window.kind, PolicyID: version, RetryAt: start.Add(window.duration)}, nil
		}
	}
	return admission.Decision{Verdict: admission.VerdictAllow}, nil
}
