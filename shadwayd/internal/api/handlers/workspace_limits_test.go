package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

type limitsStore struct {
	limits *storage.WorkspaceLimits
}

func (s *limitsStore) WorkspaceLimits(context.Context, string) (storage.WorkspaceLimits, error) {
	if s.limits == nil {
		return storage.WorkspaceLimits{}, storage.ErrNotFound
	}
	return *s.limits, nil
}

func (s *limitsStore) PutWorkspaceLimits(_ context.Context, _, _ string, l storage.WorkspaceLimits) (storage.WorkspaceLimits, error) {
	l.UpdatedAt = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	s.limits = &l
	return l, nil
}

func (s *limitsStore) OrgMonthSpend(_ context.Context, _, mode string, _ time.Time, _ string) (int64, error) {
	if mode != "live" {
		return 999, nil
	}
	return 250, nil
}

var limitsNow = time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)

func workspaceLimitsServer(t *testing.T, store *limitsStore) *Server {
	t.Helper()
	limits, err := workspacelimits.New(workspacelimits.Config{Store: store, Now: func() time.Time { return limitsNow }})
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(Deps{WorkspaceLimits: limits})
}

func TestGetWorkspaceLimitsDefaultsForEveryMember(t *testing.T) {
	server := workspaceLimitsServer(t, &limitsStore{})
	for _, p := range []reqctx.Principal{member, apiKey} {
		response, err := server.GetWorkspaceLimits(reqctx.WithPrincipal(context.Background(), p), gen.GetWorkspaceLimitsRequestObject{})
		if err != nil {
			t.Fatal(err)
		}
		got := gen.WorkspaceLimits(response.(gen.GetWorkspaceLimits200JSONResponse))
		if got.Object != "workspace_limits" || got.Currency != "usd" || got.TaskSpendMaximum != nil ||
			got.MonthlySpendMaximum != nil || got.TaskActionMaximum != nil || got.UpdatedAt != nil {
			t.Fatalf("default limits = %+v", got)
		}
		if got.MonthSpend != 250 || !got.MonthStartsAt.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("month = %d from %v, want live spend 250 from 2026-09-01", got.MonthSpend, got.MonthStartsAt)
		}
	}
}

func TestUpdateWorkspaceLimitsRequiresHumanBillingAdmin(t *testing.T) {
	store := &limitsStore{}
	server := workspaceLimitsServer(t, store)
	body := &gen.UpdateWorkspaceLimitsJSONRequestBody{Currency: "usd"}
	for _, p := range []reqctx.Principal{member, apiKey} {
		_, err := server.UpdateWorkspaceLimits(reqctx.WithPrincipal(context.Background(), p), gen.UpdateWorkspaceLimitsRequestObject{Body: body})
		if code := apiCode(t, err); code != apierror.CodeAuthorityLimitExceeded {
			t.Fatalf("principal %+v: code = %s", p, code)
		}
	}
	if store.limits != nil {
		t.Fatal("a non-admin changed the limits")
	}
}

func TestUpdateWorkspaceLimitsSavesAndReports(t *testing.T) {
	store := &limitsStore{}
	server := workspaceLimitsServer(t, store)
	ctx := reqctx.WithPrincipal(context.Background(), billingAdmin)
	task, month, actions := int64(5000), int64(20000), 40
	response, err := server.UpdateWorkspaceLimits(ctx, gen.UpdateWorkspaceLimitsRequestObject{Body: &gen.UpdateWorkspaceLimitsJSONRequestBody{
		Currency: "usd", TaskSpendMaximum: &task, MonthlySpendMaximum: &month, TaskActionMaximum: &actions,
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := gen.WorkspaceLimits(response.(gen.UpdateWorkspaceLimits200JSONResponse))
	if *got.TaskSpendMaximum != task || *got.MonthlySpendMaximum != month ||
		*got.TaskActionMaximum != actions || got.UpdatedAt == nil || got.MonthSpend != 250 {
		t.Fatalf("saved limits = %+v", got)
	}
	if store.limits == nil || *store.limits.TaskActionMaximum != 40 {
		t.Fatalf("stored = %+v", store.limits)
	}
}

func TestUpdateWorkspaceLimitsReportsTheBadField(t *testing.T) {
	server := workspaceLimitsServer(t, &limitsStore{})
	ctx := reqctx.WithPrincipal(context.Background(), billingAdmin)
	task, month := int64(2000), int64(1000)
	cases := []struct {
		name      string
		body      gen.UpdateWorkspaceLimitsJSONRequestBody
		wantParam string
	}{
		{"task cap above the month", gen.UpdateWorkspaceLimitsJSONRequestBody{Currency: "usd", TaskSpendMaximum: &task, MonthlySpendMaximum: &month}, "task_spend_maximum"},
		{"bad currency", gen.UpdateWorkspaceLimitsJSONRequestBody{Currency: "US"}, "currency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := server.UpdateWorkspaceLimits(ctx, gen.UpdateWorkspaceLimitsRequestObject{Body: &tc.body})
			if code, param := renderedError(t, err); code != "invalid_parameter" || param != tc.wantParam {
				t.Fatalf("code=%s param=%s, want invalid_parameter on %s", code, param, tc.wantParam)
			}
		})
	}
}

func TestWorkspaceLimitsUnavailableWithoutService(t *testing.T) {
	server := NewServer(Deps{})
	_, err := server.GetWorkspaceLimits(reqctx.WithPrincipal(context.Background(), member), gen.GetWorkspaceLimitsRequestObject{})
	if code := apiCode(t, err); code != apierror.CodeCapabilityUnavailable {
		t.Fatalf("code = %s", code)
	}
}

func TestMandateErrorRendersWorkspaceLimit(t *testing.T) {
	err := mandateError(&workspacelimits.LimitError{Param: "authority.spend.maximum", Message: "Spend above the workspace limit of $50.00 per task."})
	if code, param := renderedError(t, err); code != "limit_exceeded" || param != "authority.spend.maximum" {
		t.Fatalf("code=%s param=%s", code, param)
	}
}
