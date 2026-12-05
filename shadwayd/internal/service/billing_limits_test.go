package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type limitsClock struct{ at time.Time }

func (c limitsClock) Now() time.Time { return c.at }

type meterWindow struct {
	owner      string
	start, end time.Time
	meters     []string
}

type limitsStore struct {
	plan   storage.PlanEntitlement
	calls  int
	used   map[string]int64
	sums   []meterWindow
	sumErr error
}

func (s *limitsStore) GetPlanEntitlement(_ context.Context, _ string) (storage.PlanEntitlement, error) {
	s.calls++
	return s.plan, nil
}

func (s *limitsStore) SumSandboxMeters(_ context.Context, owner string, start, end time.Time, meters ...string) (map[string]int64, error) {
	s.sums = append(s.sums, meterWindow{owner: owner, start: start, end: end, meters: meters})
	if s.sumErr != nil {
		return nil, s.sumErr
	}
	out := make(map[string]int64, len(meters))
	for _, m := range meters {
		out[m] = s.used[m]
	}
	return out, nil
}

func TestBillingLimitsUsesOwnerActivationAcrossCalendarMonth(t *testing.T) {
	activation := time.Date(2026, time.January, 31, 23, 30, 0, 0, time.UTC)
	now := time.Date(2026, time.February, 1, 0, 5, 0, 0, time.UTC)
	limits, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	store := &limitsStore{plan: storage.PlanEntitlement{Plan: billingplan.Sandbox, SandboxActivatedAt: &activation, Limits: limits}}
	svc, err := NewBillingLimits(store, limitsClock{at: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, actor := range []BillingActor{{OrgID: "org", Mode: "live", CanManage: true}, {OrgID: "org", UserID: "user", Mode: "test", CanManage: true}} {
		if _, err := svc.Read(context.Background(), actor); !errors.Is(err, ErrBillingPermission) && !errors.Is(err, ErrLiveModeRequired) {
			t.Fatalf("unauthorized read error=%v", err)
		}
	}
	if store.calls != 0 {
		t.Fatal("unauthorized read reached plan storage")
	}
	view, err := svc.Read(context.Background(), BillingActor{OrgID: "org", UserID: "user", Mode: "live", CanManage: true})
	if err != nil {
		t.Fatal(err)
	}
	if view.SandboxPeriodStart == nil || !view.SandboxPeriodStart.Equal(activation) || view.SandboxPeriodEnd == nil || !view.SandboxPeriodEnd.Equal(activation.Add(30*24*time.Hour)) {
		t.Fatalf("owner period=%+v", view)
	}
	wantDailyReset := time.Date(2026, time.February, 2, 0, 0, 0, 0, time.UTC)
	if view.DailyResetAt == nil || !view.DailyResetAt.Equal(wantDailyReset) {
		t.Fatalf("daily reset=%v, want %v", view.DailyResetAt, wantDailyReset)
	}
	view.Plan.Limits.PeriodQuotas["deep_search_count"] = 999
	if store.plan.Limits.PeriodQuotas["deep_search_count"] != 10 {
		t.Fatal("returned limits mutated stored plan")
	}
}

func TestBillingLimitsReportsPooledSandboxUsage(t *testing.T) {
	activation := time.Date(2026, time.January, 10, 8, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.January, 20, 15, 30, 0, 0, time.UTC)
	owner := "owner_hash"
	sandbox, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	developer, err := billingplan.Standard(billingplan.Developer)
	if err != nil {
		t.Fatal(err)
	}
	actor := BillingActor{OrgID: "org", UserID: "user", Mode: "live", CanManage: true}

	cases := []struct {
		name      string
		plan      storage.PlanEntitlement
		wantUsage bool
	}{
		{
			name:      "activated sandbox owner",
			plan:      storage.PlanEntitlement{Plan: billingplan.Sandbox, Limits: sandbox, SandboxOwnerHash: &owner, SandboxActivatedAt: &activation},
			wantUsage: true,
		},
		{
			name: "sandbox without owner binding",
			plan: storage.PlanEntitlement{Plan: billingplan.Sandbox, Limits: sandbox, SandboxActivatedAt: &activation},
		},
		{
			name: "sandbox before activation",
			plan: storage.PlanEntitlement{Plan: billingplan.Sandbox, Limits: sandbox, SandboxOwnerHash: &owner},
		},
		{
			name: "paid plan",
			plan: storage.PlanEntitlement{Plan: billingplan.Developer, Limits: developer, SandboxOwnerHash: &owner, SandboxActivatedAt: &activation},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &limitsStore{plan: tc.plan, used: map[string]int64{"deep_search_count": 3, "standard_search_count": 7, "email_sent_count": 4}}
			svc, err := NewBillingLimits(store, limitsClock{at: now})
			if err != nil {
				t.Fatal(err)
			}
			view, err := svc.Read(context.Background(), actor)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantUsage {
				if view.Usage != nil || len(store.sums) != 0 {
					t.Fatalf("usage=%+v sums=%+v, want none", view.Usage, store.sums)
				}
				return
			}
			if view.Usage == nil {
				t.Fatal("usage missing")
			}
			if len(view.Usage.Period) != len(sandbox.PeriodQuotas) {
				t.Fatalf("period meters=%v, want one per quota %v", view.Usage.Period, sandbox.PeriodQuotas)
			}
			if view.Usage.Period["deep_search_count"] != 3 || view.Usage.Period["standard_search_count"] != 7 || view.Usage.Period["inbound_email_count"] != 0 {
				t.Fatalf("period usage=%v", view.Usage.Period)
			}
			if view.Usage.OutboundEmails != 4 {
				t.Fatalf("outbound emails=%d, want 4", view.Usage.OutboundEmails)
			}
			if len(store.sums) != 2 {
				t.Fatalf("sums=%+v, want period and daily", store.sums)
			}
			period, daily := store.sums[0], store.sums[1]
			if period.owner != owner || !period.start.Equal(*view.SandboxPeriodStart) || !period.end.Equal(*view.SandboxPeriodEnd) || slices.Contains(period.meters, "email_sent_count") {
				t.Fatalf("period window=%+v", period)
			}
			wantDayStart := time.Date(2026, time.January, 20, 0, 0, 0, 0, time.UTC)
			if daily.owner != owner || !daily.start.Equal(wantDayStart) || !daily.end.Equal(*view.DailyResetAt) || !slices.Equal(daily.meters, []string{"email_sent_count"}) {
				t.Fatalf("daily window=%+v", daily)
			}
		})
	}
}

func TestBillingLimitsSurfacesUsageReadError(t *testing.T) {
	activation := time.Date(2026, time.January, 10, 8, 0, 0, 0, time.UTC)
	owner := "owner_hash"
	limits, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("db down")
	store := &limitsStore{plan: storage.PlanEntitlement{Plan: billingplan.Sandbox, Limits: limits, SandboxOwnerHash: &owner, SandboxActivatedAt: &activation}, sumErr: wantErr}
	svc, err := NewBillingLimits(store, limitsClock{at: activation.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Read(context.Background(), BillingActor{OrgID: "org", UserID: "user", Mode: "live", CanManage: true}); !errors.Is(err, wantErr) {
		t.Fatalf("err=%v, want %v", err, wantErr)
	}
}
