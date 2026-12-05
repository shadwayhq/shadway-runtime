package ontology

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

func TestApprovalRoutesCompileAndRenderBack(t *testing.T) {
	high := gen.ConsequenceTier("high")
	after, timeout := "4h", "1d"
	fallback := gen.ApprovalRouteRuleOnTimeout("fallback")
	text := "Ask the vendor to hold the price."
	rules := []gen.ApprovalRouteRule{{
		Tier:     &high,
		Assignee: gen.ApprovalAssignee{Kind: "role", Id: "wrl_finance"},
		Backup:   &gen.ApprovalAssignee{Kind: "person", Id: "user_cfo"}, NotifyBackupAfter: &after,
		Timeout: &timeout, OnTimeout: &fallback, Fallback: &text,
		WorkingHours: &gen.WorkingHours{Timezone: "America/New_York", Start: "09:00", End: "17:00"},
	}}
	routing, err := CompileApprovalRoutes(rules, "routes")
	if err != nil {
		t.Fatal(err)
	}
	got := routing.Routes[0]
	if got.Tier != shadway.ConsequenceHigh || got.NotifyAfter != 4*time.Hour || got.Timeout != 24*time.Hour ||
		got.OnTimeout != shadway.OnTimeoutFallback || got.Fallback != text || len(got.WorkingHours.Days) != 5 {
		t.Fatalf("compiled = %+v", got)
	}
	view := ApprovalRoutesView(routing)[0]
	if *view.NotifyBackupAfter != "4h" || *view.Timeout != "1d" || string(*view.OnTimeout) != "fallback" ||
		view.WorkingHours.Start != "09:00" || len(*view.WorkingHours.Weekdays) != 5 {
		t.Fatalf("view = %+v", view)
	}
	again, err := CompileApprovalRoutes(ApprovalRoutesView(routing), "routes")
	if err != nil || !reflect.DeepEqual(again, routing) {
		t.Fatalf("round trip = %+v, %v", again, err)
	}

	// "expire" is the public name for the runtime's unset rule.
	expire := gen.ApprovalRouteRuleOnTimeout("expire")
	plain, err := CompileApprovalRoutes([]gen.ApprovalRouteRule{{Assignee: gen.ApprovalAssignee{Kind: "person", Id: "u"}, OnTimeout: &expire}}, "routes")
	if err != nil || plain.Routes[0].OnTimeout != "" {
		t.Fatalf("expire = %+v, %v", plain, err)
	}
}

func TestApprovalRouteErrorsNameTheField(t *testing.T) {
	bad := "90x"
	skip := gen.ApprovalRouteRuleOnTimeout("skip")
	cases := []struct {
		name      string
		rule      gen.ApprovalRouteRule
		wantParam string
	}{
		{name: "bad interval", rule: gen.ApprovalRouteRule{Assignee: gen.ApprovalAssignee{Kind: "person", Id: "u"}, Timeout: &bad}, wantParam: "routes[0].timeout"},
		{name: "fallback text on skip", rule: gen.ApprovalRouteRule{Assignee: gen.ApprovalAssignee{Kind: "person", Id: "u"}, OnTimeout: &skip, Fallback: &bad}, wantParam: "routes[0]"},
		{name: "bad timezone", rule: gen.ApprovalRouteRule{Assignee: gen.ApprovalAssignee{Kind: "person", Id: "u"},
			WorkingHours: &gen.WorkingHours{Timezone: "Mars/Base", Start: "09:00", End: "17:00"}}, wantParam: "routes[0].working_hours.timezone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CompileApprovalRoutes([]gen.ApprovalRouteRule{tc.rule}, "routes")
			var e *Error
			if !errors.As(err, &e) || e.Param != tc.wantParam {
				t.Fatalf("err = %v, want param %s", err, tc.wantParam)
			}
		})
	}
}
