package app

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
)

type testPlanRequests struct {
	organizations []string
	decision      admission.Decision
	err           error
}

func (s *testPlanRequests) AdmitPlanRequest(_ context.Context, orgID string) (admission.Decision, error) {
	s.organizations = append(s.organizations, orgID)
	return s.decision, s.err
}

type testOperationalEdge struct {
	calls    int
	decision admission.Decision
}

func (a *testOperationalEdge) AdmitEdge(context.Context, admission.Request) (admission.Decision, error) {
	a.calls++
	return a.decision, nil
}

func TestPlanEdgeAdmissionPreservesBothGates(t *testing.T) {
	cases := []struct {
		name        string
		plan        admission.Verdict
		operational admission.Verdict
		want        admission.Verdict
		wantCalls   int
	}{
		{name: "plan defers", plan: admission.VerdictDefer, operational: admission.VerdictAllow, want: admission.VerdictDefer},
		{name: "operator defers", plan: admission.VerdictAllow, operational: admission.VerdictDefer, want: admission.VerdictDefer, wantCalls: 2},
		{name: "both allow", plan: admission.VerdictAllow, operational: admission.VerdictAllow, want: admission.VerdictAllow, wantCalls: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plans := &testPlanRequests{decision: admission.Decision{Verdict: tc.plan}}
			operational := &testOperationalEdge{decision: admission.Decision{Verdict: tc.operational}}
			edge := &planEdgeAdmission{plans: plans, operational: operational}
			for _, mode := range []string{"live", "test"} {
				got, err := edge.AdmitEdge(context.Background(), admission.Request{OrgID: "org", Mode: mode})
				if err != nil || got.Verdict != tc.want {
					t.Fatalf("decision=%+v err=%v", got, err)
				}
			}
			if operational.calls != tc.wantCalls || len(plans.organizations) != 2 || plans.organizations[0] != plans.organizations[1] {
				t.Fatalf("gates called incorrectly: %+v %+v", plans, operational)
			}
		})
	}
}

func TestPlanEdgeAdmissionSkipsPlanCeilingsForDashboardSessions(t *testing.T) {
	cases := []struct {
		name          string
		principal     reqctx.Principal
		wantPlanCalls int
	}{
		{name: "dashboard session", principal: reqctx.Principal{OrgID: "org", HumanUserID: "user_1", ActorID: "act_1"}},
		{name: "api key", principal: reqctx.Principal{OrgID: "org", APIKeyID: "ak_1"}, wantPlanCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The plan would refuse; only API traffic should ever see that.
			plans := &testPlanRequests{decision: admission.Decision{Verdict: admission.VerdictDefer}}
			operational := &testOperationalEdge{decision: admission.Decision{Verdict: admission.VerdictAllow}}
			edge := &planEdgeAdmission{plans: plans, operational: operational}
			ctx := reqctx.WithPrincipal(context.Background(), tc.principal)
			got, err := edge.AdmitEdge(ctx, admission.Request{OrgID: "org", Mode: "live"})
			if err != nil {
				t.Fatalf("AdmitEdge: %v", err)
			}
			if len(plans.organizations) != tc.wantPlanCalls {
				t.Fatalf("plan checked %d times, want %d", len(plans.organizations), tc.wantPlanCalls)
			}
			if tc.wantPlanCalls == 0 && (got.Verdict != admission.VerdictAllow || operational.calls != 1) {
				t.Fatalf("session decision=%+v operational calls=%d, want allowed through operational limits", got, operational.calls)
			}
		})
	}
}

func TestPlanEdgeFailureRequiresClosedAdmission(t *testing.T) {
	edge := &planEdgeAdmission{plans: &testPlanRequests{err: errors.New("database unavailable")}}
	if _, err := edge.AdmitEdge(context.Background(), admission.Request{OrgID: "org"}); !errors.Is(err, admission.ErrPlanAdmissionUnavailable) {
		t.Fatalf("error=%v", err)
	}
	configured, soft := buildEdgeAdmission(config.EdgeConfig{}, nil, nil, nil)
	if configured == nil || soft.MaxKeys != 0 {
		t.Fatal("disabling optional limiter removed mandatory plan admission")
	}
}
