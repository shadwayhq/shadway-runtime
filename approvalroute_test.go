package shadway

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestRouteForPicksTheHighestCoveringTier(t *testing.T) {
	ops := Assignee{Kind: AssigneeRole, Ref: "wrl_ops"}
	finance := Assignee{Kind: AssigneeRole, Ref: "wrl_finance"}
	cfo := Assignee{Kind: AssigneePerson, Ref: "user_cfo"}
	routing := ApprovalRouting{Routes: []ApprovalRoute{
		{Assignee: ops},
		{Tier: ConsequenceCritical, Assignee: cfo},
		{Tier: ConsequenceHigh, Assignee: finance},
	}}
	cases := []struct {
		level ConsequenceLevel
		want  Assignee
	}{
		{level: ConsequenceNone, want: ops},
		{level: ConsequenceModerate, want: ops},
		{level: ConsequenceHigh, want: finance},
		{level: ConsequenceCritical, want: cfo},
		{level: "unknown", want: ops},
	}
	for _, tc := range cases {
		got, ok := routing.RouteFor(tc.level)
		if !ok || got.Assignee != tc.want {
			t.Errorf("RouteFor(%q) = %+v, %v; want %+v", tc.level, got, ok, tc.want)
		}
	}

	// Without a catch-all, a level below every tier is unrouted.
	partial := ApprovalRouting{Routes: []ApprovalRoute{{Tier: ConsequenceHigh, Assignee: finance}}}
	if _, ok := partial.RouteFor(ConsequenceLow); ok {
		t.Fatal("a low-consequence pause matched a high-tier route")
	}
	if _, ok := (ApprovalRouting{}).RouteFor(ConsequenceCritical); ok {
		t.Fatal("empty routing routed a pause")
	}
}

func TestApprovalRoutingValidation(t *testing.T) {
	person := Assignee{Kind: AssigneePerson, Ref: "user_1"}
	backup := Assignee{Kind: AssigneeRole, Ref: "wrl_1"}
	cases := []struct {
		name    string
		route   ApprovalRoute
		wantErr string
	}{
		{name: "minimal", route: ApprovalRoute{Assignee: person}},
		{name: "full", route: ApprovalRoute{
			Tier: ConsequenceHigh, Assignee: person, Backup: &backup, NotifyAfter: time.Hour,
			Timeout: 4 * time.Hour, OnTimeout: OnTimeoutFallback, Fallback: "Send the holding reply.",
			WorkingHours: &WorkingHours{StartMinute: 540, EndMinute: 1020, TimeZone: "America/New_York"},
		}},
		{name: "bad kind", route: ApprovalRoute{Assignee: Assignee{Kind: "team", Ref: "x"}}, wantErr: "unknown kind"},
		{name: "empty ref", route: ApprovalRoute{Assignee: Assignee{Kind: AssigneePerson}}, wantErr: "ref must"},
		{name: "backup without delay", route: ApprovalRoute{Assignee: person, Backup: &backup}, wantErr: "set together"},
		{name: "delay without backup", route: ApprovalRoute{Assignee: person, NotifyAfter: time.Hour}, wantErr: "set together"},
		{name: "backup is assignee", route: ApprovalRoute{Assignee: person, Backup: &person, NotifyAfter: time.Hour}, wantErr: "differ"},
		{name: "timeout too short", route: ApprovalRoute{Assignee: person, Timeout: time.Second}, wantErr: "timeout must"},
		{name: "timeout too long", route: ApprovalRoute{Assignee: person, Timeout: 8 * 24 * time.Hour}, wantErr: "timeout must"},
		{name: "escalates after timeout", route: ApprovalRoute{Assignee: person, Backup: &backup, NotifyAfter: 2 * time.Hour, Timeout: time.Hour}, wantErr: "shorter"},
		{name: "fallback missing", route: ApprovalRoute{Assignee: person, OnTimeout: OnTimeoutFallback}, wantErr: "fallback must"},
		{name: "fallback on skip", route: ApprovalRoute{Assignee: person, OnTimeout: OnTimeoutSkip, Fallback: "x"}, wantErr: "only used"},
		{name: "unknown rule", route: ApprovalRoute{Assignee: person, OnTimeout: "approve"}, wantErr: "unknown on_timeout"},
		{name: "bad tier", route: ApprovalRoute{Tier: "severe", Assignee: person}, wantErr: "unknown tier"},
		{name: "bad hours", route: ApprovalRoute{Assignee: person, WorkingHours: &WorkingHours{TimeZone: "Mars/Base"}}, wantErr: "working hours"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ApprovalRouting{Routes: []ApprovalRoute{tc.route}}.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}

	dup := ApprovalRouting{Routes: []ApprovalRoute{{Assignee: person}, {Assignee: backup}}}
	if err := dup.Validate(); err == nil {
		t.Fatal("two catch-all routes were accepted")
	}
}

func TestWorkingHoursContainsAndNextOpen(t *testing.T) {
	// 09:00-17:00 New York, weekdays.
	w := WorkingHours{StartMinute: 540, EndMinute: 1020, TimeZone: "America/New_York",
		Days: []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday}}
	ny, _ := time.LoadLocation("America/New_York")
	friEvening := time.Date(2026, 10, 2, 18, 0, 0, 0, ny)
	monMorning := time.Date(2026, 10, 5, 9, 0, 0, 0, ny)
	if w.Contains(friEvening) {
		t.Fatal("Friday 18:00 counted as working hours")
	}
	if !w.Contains(monMorning) {
		t.Fatal("Monday 09:00 not counted as working hours")
	}
	got, ok := w.NextOpen(friEvening)
	if !ok || !got.Equal(monMorning) {
		t.Fatalf("NextOpen(Fri 18:00) = %s, %v; want Monday 09:00", got, ok)
	}
	inside := time.Date(2026, 10, 5, 11, 30, 0, 0, ny)
	if got, _ := w.NextOpen(inside); !got.Equal(inside) {
		t.Fatalf("NextOpen inside hours moved the time to %s", got)
	}
	if _, ok := (WorkingHours{StartMinute: 60, EndMinute: 60, TimeZone: "UTC"}).NextOpen(friEvening); ok {
		t.Fatal("an empty window reported an opening")
	}
}

// A mandate that routes nothing must sign exactly as it did before routing
// existed, or every stored mandate would fail verification.
func TestUnroutedMandateSigningBytesAreUnchanged(t *testing.T) {
	m := Mandate{ID: "m", Version: 1, TaskID: "m", ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	raw, err := m.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("approvals")) {
		t.Fatalf("unrouted mandate signs an approvals key: %s", raw)
	}
	m.Approvals = ApprovalRouting{Routes: []ApprovalRoute{{Assignee: Assignee{Kind: AssigneeRole, Ref: "wrl_1"}}}}
	raw, err = m.SigningBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"approvals":{"routes":[{"assignee":{"kind":"role","ref":"wrl_1"}}]}`)) {
		t.Fatalf("routed mandate does not sign its routing: %s", raw)
	}
}
