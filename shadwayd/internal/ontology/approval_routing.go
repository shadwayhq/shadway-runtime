package ontology

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// onTimeoutPause is the public name for the runtime's unset no-answer rule:
// the request expires and the mandate pauses, as before routing existed.
const onTimeoutPause = "expire"

// compileApprovalRouting maps authority.approval.routes onto the signed
// routing. The runtime validates the result again when it signs.
func compileApprovalRouting(a gen.Authority) (shadway.ApprovalRouting, error) {
	if a.Approval == nil || a.Approval.Routes == nil {
		return shadway.ApprovalRouting{}, nil
	}
	return CompileApprovalRoutes(*a.Approval.Routes, "authority.approval.routes")
}

// CompileApprovalRoutes maps public routing rules onto the runtime's routing,
// naming param in any error. Assignee references are copied as given; the
// caller checks that they exist in the workspace.
func CompileApprovalRoutes(rules []gen.ApprovalRouteRule, param string) (shadway.ApprovalRouting, error) {
	if len(rules) == 0 {
		return shadway.ApprovalRouting{}, nil
	}
	routes := make([]shadway.ApprovalRoute, 0, len(rules))
	for i, rule := range rules {
		path := fmt.Sprintf("%s[%d]", param, i)
		route, err := compileRoute(rule, path)
		if err != nil {
			return shadway.ApprovalRouting{}, err
		}
		if err := (shadway.ApprovalRouting{Routes: []shadway.ApprovalRoute{route}}).Validate(); err != nil {
			return shadway.ApprovalRouting{}, paramErr(path, strings.TrimPrefix(err.Error(), "route 0: "))
		}
		routes = append(routes, route)
	}
	out := shadway.ApprovalRouting{Routes: routes}
	if err := out.Validate(); err != nil {
		return shadway.ApprovalRouting{}, paramErr(param, err.Error())
	}
	return out, nil
}

func compileRoute(rule gen.ApprovalRouteRule, path string) (shadway.ApprovalRoute, error) {
	route := shadway.ApprovalRoute{Assignee: assignee(rule.Assignee)}
	if rule.Tier != nil {
		route.Tier = shadway.ConsequenceLevel(*rule.Tier)
	}
	if rule.Backup != nil {
		backup := assignee(*rule.Backup)
		route.Backup = &backup
	}
	if rule.NotifyBackupAfter != nil {
		d, err := parseInterval(*rule.NotifyBackupAfter)
		if err != nil {
			return shadway.ApprovalRoute{}, paramErr(path+".notify_backup_after", err.Error())
		}
		route.NotifyAfter = d
	}
	if rule.Timeout != nil {
		d, err := parseInterval(*rule.Timeout)
		if err != nil {
			return shadway.ApprovalRoute{}, paramErr(path+".timeout", err.Error())
		}
		route.Timeout = d
	}
	if rule.OnTimeout != nil && string(*rule.OnTimeout) != onTimeoutPause {
		route.OnTimeout = shadway.OnTimeout(*rule.OnTimeout)
	}
	if rule.Fallback != nil {
		route.Fallback = strings.TrimSpace(*rule.Fallback)
	}
	if rule.WorkingHours != nil {
		hours, err := compileWorkingHours(*rule.WorkingHours, path+".working_hours")
		if err != nil {
			return shadway.ApprovalRoute{}, err
		}
		route.WorkingHours = hours
	}
	return route, nil
}

func assignee(a gen.ApprovalAssignee) shadway.Assignee {
	return shadway.Assignee{Kind: shadway.AssigneeKind(a.Kind), Ref: strings.TrimSpace(a.Id)}
}

func compileWorkingHours(w gen.WorkingHours, path string) (*shadway.WorkingHours, error) {
	start, err := parseClock(w.Start)
	if err != nil {
		return nil, paramErr(path+".start", err.Error())
	}
	end, err := parseClock(w.End)
	if err != nil {
		return nil, paramErr(path+".end", err.Error())
	}
	if _, err := time.LoadLocation(w.Timezone); w.Timezone == "" || err != nil {
		return nil, paramErr(path+".timezone", fmt.Sprintf("unknown timezone %q", w.Timezone))
	}
	out := &shadway.WorkingHours{StartMinute: start, EndMinute: end, TimeZone: w.Timezone}
	days := []string{"monday", "tuesday", "wednesday", "thursday", "friday"}
	if w.Weekdays != nil {
		days = *w.Weekdays
	}
	seen := make(map[time.Weekday]struct{}, len(days))
	for _, d := range days {
		day, ok := weekday(gen.QuietHoursWeekdays(d))
		if !ok {
			return nil, paramErr(path+".weekdays", fmt.Sprintf("unknown weekday %q", d))
		}
		if _, dup := seen[day]; dup {
			return nil, paramErr(path+".weekdays", fmt.Sprintf("duplicate weekday %q", d))
		}
		seen[day] = struct{}{}
		out.Days = append(out.Days, day)
	}
	return out, nil
}

// ApprovalRoutesView renders runtime routing in its public form, the inverse
// of CompileApprovalRoutes.
func ApprovalRoutesView(routing shadway.ApprovalRouting) []gen.ApprovalRouteRule {
	out := make([]gen.ApprovalRouteRule, 0, len(routing.Routes))
	for _, r := range routing.Routes {
		rule := gen.ApprovalRouteRule{Assignee: AssigneeView(r.Assignee)}
		if r.Tier != "" {
			tier := gen.ConsequenceTier(r.Tier)
			rule.Tier = &tier
		}
		if r.Backup != nil {
			backup := AssigneeView(*r.Backup)
			rule.Backup = &backup
		}
		if r.NotifyAfter > 0 {
			s := FormatInterval(r.NotifyAfter)
			rule.NotifyBackupAfter = &s
		}
		if r.Timeout > 0 {
			s := FormatInterval(r.Timeout)
			rule.Timeout = &s
		}
		onTimeout := gen.ApprovalRouteRuleOnTimeout(OnTimeoutName(r.OnTimeout))
		rule.OnTimeout = &onTimeout
		if r.Fallback != "" {
			fallback := r.Fallback
			rule.Fallback = &fallback
		}
		if r.WorkingHours != nil {
			rule.WorkingHours = workingHoursView(*r.WorkingHours)
		}
		out = append(out, rule)
	}
	return out
}

// AssigneeView renders a runtime assignee in its public form.
func AssigneeView(a shadway.Assignee) gen.ApprovalAssignee {
	return gen.ApprovalAssignee{Kind: gen.ApprovalAssigneeKind(a.Kind), Id: a.Ref}
}

// OnTimeoutName is the public name of a no-answer rule.
func OnTimeoutName(r shadway.OnTimeout) string {
	if r == "" {
		return onTimeoutPause
	}
	return string(r)
}

// FormatInterval renders a duration in the largest whole unit the public
// interval grammar allows: 7d, 4h, 90m.
func FormatInterval(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	case d%time.Hour == 0:
		return strconv.FormatInt(int64(d/time.Hour), 10) + "h"
	default:
		return strconv.FormatInt(int64(d/time.Minute), 10) + "m"
	}
}

func workingHoursView(w shadway.WorkingHours) *gen.WorkingHours {
	days := make([]string, 0, len(w.Days))
	for _, d := range w.Days {
		days = append(days, strings.ToLower(d.String()))
	}
	return &gen.WorkingHours{
		Start: clockString(w.StartMinute), End: clockString(w.EndMinute), Timezone: w.TimeZone, Weekdays: &days,
	}
}

func clockString(minutes int) string {
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}
