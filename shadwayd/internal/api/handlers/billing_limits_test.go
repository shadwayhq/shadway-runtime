package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type handlerLimitsStore struct {
	plan storage.PlanEntitlement
	used map[string]int64
}

func (s handlerLimitsStore) GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error) {
	return s.plan, nil
}

func (s handlerLimitsStore) SumSandboxMeters(_ context.Context, _ string, _, _ time.Time, meters ...string) (map[string]int64, error) {
	out := make(map[string]int64, len(meters))
	for _, m := range meters {
		out[m] = s.used[m]
	}
	return out, nil
}

type handlerLimitsClock struct{ at time.Time }

func (c handlerLimitsClock) Now() time.Time { return c.at }

func TestBillingLimitsHandlerRequiresHumanAndReturnsEffectivePlan(t *testing.T) {
	limits, err := billingplan.Standard(billingplan.Developer)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	svc, err := service.NewBillingLimits(handlerLimitsStore{plan: storage.PlanEntitlement{
		Version: "plan_v1", Plan: billingplan.Developer, EffectiveAt: now.Add(-time.Hour), Limits: limits,
	}}, handlerLimitsClock{at: now})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Deps{BillingLimits: svc})
	for _, p := range []reqctx.Principal{{OrgID: "org", Mode: "live", APIKeyID: "key", BillingAdmin: true}, {OrgID: "org", Mode: "live", HumanUserID: "human"}} {
		ctx := reqctx.WithPrincipal(context.Background(), p)
		_, err := server.GetBillingLimits(ctx, gen.GetBillingLimitsRequestObject{})
		var apiErr *apierror.Error
		if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
			t.Fatalf("permission=%v", err)
		}
	}
	ctx := reqctx.WithPrincipal(context.Background(), reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human", BillingAdmin: true})
	response, err := server.GetBillingLimits(ctx, gen.GetBillingLimitsRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	view, ok := response.(gen.GetBillingLimits200JSONResponse)
	if !ok || view.Plan != "developer" || view.Version != "plan_v1" || view.Limits.ExecutionSlots != 5 || view.Limits.PeriodQuotas == nil || view.SandboxPeriodEnd != nil || view.Usage != nil || !view.DataAsOf.Equal(now) {
		t.Fatalf("limits=%+v", response)
	}
}

func TestBillingLimitsHandlerReturnsSandboxUsage(t *testing.T) {
	limits, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	activation := now.Add(-48 * time.Hour)
	owner := "owner_hash"
	svc, err := service.NewBillingLimits(handlerLimitsStore{
		plan: storage.PlanEntitlement{
			Version: "plan_v1", Plan: billingplan.Sandbox, EffectiveAt: activation, Limits: limits,
			SandboxOwnerHash: &owner, SandboxActivatedAt: &activation,
		},
		used: map[string]int64{"deep_search_count": 2, "email_sent_count": 9},
	}, handlerLimitsClock{at: now})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Deps{BillingLimits: svc})
	ctx := reqctx.WithPrincipal(context.Background(), reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human", BillingAdmin: true})
	response, err := server.GetBillingLimits(ctx, gen.GetBillingLimitsRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	view, ok := response.(gen.GetBillingLimits200JSONResponse)
	if !ok || view.Usage == nil {
		t.Fatalf("limits=%+v", response)
	}
	if view.Usage.Period["deep_search_count"] != 2 || len(view.Usage.Period) != len(limits.PeriodQuotas) || view.Usage.Daily.OutboundEmails != 9 {
		t.Fatalf("usage=%+v", view.Usage)
	}
}
