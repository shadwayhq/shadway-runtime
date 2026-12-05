package shadway

import (
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

// Bounds on a routed approval's wait. MaxApprovalTimeout matches the longest
// single wait a hosted approval request accepts; "keep waiting" extends in
// windows no longer than this.
const (
	MinApprovalTimeout = time.Minute
	MaxApprovalTimeout = 7 * 24 * time.Hour
	maxApprovalRoutes  = 5
	maxFallbackRunes   = 500
	maxAssigneeRefLen  = 200
)

// ApprovalRouting is the mandate's signed answer to "who is asked, and what
// happens if nobody answers" when an action pauses for a person. It is policy
// the principal agreed to, so it rides in the signed bytes: the model can
// neither pick its own approver nor shorten a wait. The zero value routes
// nothing, and a pause then behaves exactly as it did before routing existed:
// anyone in the workspace may answer and an unanswered request pauses the task
// after the runtime's default timeout.
type ApprovalRouting struct {
	// Routes are matched by the paused action's consequence level: the route
	// with the highest Tier at or below the level wins, ties going to the
	// first declared. A level no route covers is unrouted.
	Routes []ApprovalRoute `json:"routes,omitempty"`
}

// AssigneeKind says whether an assignee names one person or a workspace role.
type AssigneeKind string

// Assignee kinds.
const (
	AssigneePerson AssigneeKind = "person"
	AssigneeRole   AssigneeKind = "role"
)

// Assignee is who an approval is routed to. Ref is opaque to the runtime: a
// person's identity-provider user id, or a workspace role id. The application
// resolves it; the runtime only carries it.
type Assignee struct {
	Kind AssigneeKind `json:"kind"`
	Ref  string       `json:"ref"`
}

// OnTimeout is what happens when nobody answers a routed approval in time.
type OnTimeout string

// No-answer rules. None of them ever approves: the runtime never turns
// silence into consent.
const (
	// OnTimeoutWait keeps waiting: the request's deadline extends in Timeout
	// windows until the mandate's authority expires.
	OnTimeoutWait OnTimeout = "wait"
	// OnTimeoutSkip skips the action: the request closes as skipped and the
	// task continues as if the action had been declined.
	OnTimeoutSkip OnTimeout = "skip"
	// OnTimeoutFallback skips the action and hands the planner the route's
	// declared safe alternative (Fallback) as the reason.
	OnTimeoutFallback OnTimeout = "fallback"
)

// ApprovalRoute is one routing rule.
type ApprovalRoute struct {
	// Tier is the least consequence level this route covers. Empty covers
	// every level.
	Tier ConsequenceLevel `json:"tier,omitempty"`
	// Assignee may decide the approval from the moment it is raised.
	Assignee Assignee `json:"assignee"`
	// Backup is asked too once NotifyAfter passes without an answer, and may
	// then decide it. Backup and NotifyAfter are set together or not at all.
	Backup      *Assignee     `json:"backup,omitempty"`
	NotifyAfter time.Duration `json:"notify_after,omitempty"`
	// Timeout is how long the request waits for an answer before OnTimeout
	// applies. Zero uses the runtime's default approval timeout.
	Timeout time.Duration `json:"timeout,omitempty"`
	// OnTimeout is the no-answer rule. Empty behaves as before routing: the
	// request expires and the task pauses, resumable.
	OnTimeout OnTimeout `json:"on_timeout,omitempty"`
	// Fallback is the safe alternative OnTimeoutFallback hands the planner,
	// such as "send the standard holding reply instead". Required for, and
	// only for, OnTimeoutFallback.
	Fallback string `json:"fallback,omitempty"`
	// WorkingHours, when set, delays escalation to the backup until the next
	// moment inside these hours, so a backup is not woken at night.
	WorkingHours *WorkingHours `json:"working_hours,omitempty"`
}

// WorkingHours is a weekly window in one IANA timezone: StartMinute inclusive
// to EndMinute exclusive, minutes since local midnight, on Days (empty means
// every day). A window whose end is before its start runs past midnight.
type WorkingHours struct {
	StartMinute int            `json:"start_minute"`
	EndMinute   int            `json:"end_minute"`
	TimeZone    string         `json:"time_zone"`
	Days        []time.Weekday `json:"days,omitempty"`
}

// RouteFor returns the route governing a pause at level, and false when the
// routing covers no such level. An unknown level ranks as none, so it matches
// only a route that covers every level.
func (r ApprovalRouting) RouteFor(level ConsequenceLevel) (ApprovalRoute, bool) {
	if !level.Valid() {
		level = ConsequenceNone
	}
	best := -1
	for i, route := range r.Routes {
		if !level.AtLeast(route.tier()) {
			continue
		}
		if best < 0 || consequenceRank[route.tier()] > consequenceRank[r.Routes[best].tier()] {
			best = i
		}
	}
	if best < 0 {
		return ApprovalRoute{}, false
	}
	return r.Routes[best], true
}

// TimeoutOr returns the route's wait, or fallback when it sets none.
func (r ApprovalRoute) TimeoutOr(fallback time.Duration) time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return fallback
}

func (r ApprovalRoute) tier() ConsequenceLevel {
	if r.Tier == "" {
		return ConsequenceNone
	}
	return r.Tier
}

// Validate rejects routing that could not be enforced as written.
func (r ApprovalRouting) Validate() error {
	if len(r.Routes) > maxApprovalRoutes {
		return fmt.Errorf("at most %d routes", maxApprovalRoutes)
	}
	seen := make(map[ConsequenceLevel]struct{}, len(r.Routes))
	for i, route := range r.Routes {
		if err := route.validate(); err != nil {
			return fmt.Errorf("route %d: %w", i, err)
		}
		if _, dup := seen[route.tier()]; dup {
			return fmt.Errorf("route %d: another route already covers tier %q", i, route.tier())
		}
		seen[route.tier()] = struct{}{}
	}
	return nil
}

func (r ApprovalRoute) validate() error {
	if r.Tier != "" && !r.Tier.Valid() {
		return fmt.Errorf("unknown tier %q", r.Tier)
	}
	if err := r.Assignee.validate(); err != nil {
		return fmt.Errorf("assignee: %w", err)
	}
	if (r.Backup == nil) != (r.NotifyAfter == 0) {
		return fmt.Errorf("backup and notify_after are set together")
	}
	if r.Backup != nil {
		if err := r.Backup.validate(); err != nil {
			return fmt.Errorf("backup: %w", err)
		}
		if *r.Backup == r.Assignee {
			return fmt.Errorf("backup must differ from the assignee")
		}
	}
	if r.Timeout != 0 && (r.Timeout < MinApprovalTimeout || r.Timeout > MaxApprovalTimeout) {
		return fmt.Errorf("timeout must be between %s and %s", MinApprovalTimeout, MaxApprovalTimeout)
	}
	if r.NotifyAfter < 0 {
		return fmt.Errorf("notify_after must not be negative")
	}
	if r.NotifyAfter > 0 && r.Timeout > 0 && r.NotifyAfter >= r.Timeout {
		return fmt.Errorf("notify_after must be shorter than the timeout")
	}
	switch r.OnTimeout {
	case "", OnTimeoutWait, OnTimeoutSkip:
		if r.Fallback != "" {
			return fmt.Errorf("fallback is only used with on_timeout fallback")
		}
	case OnTimeoutFallback:
		if r.Fallback == "" || utf8.RuneCountInString(r.Fallback) > maxFallbackRunes {
			return fmt.Errorf("fallback must contain 1 to %d characters", maxFallbackRunes)
		}
	default:
		return fmt.Errorf("unknown on_timeout %q", r.OnTimeout)
	}
	if r.WorkingHours != nil {
		if err := r.WorkingHours.validate(); err != nil {
			return fmt.Errorf("working hours: %w", err)
		}
	}
	return nil
}

func (a Assignee) validate() error {
	if a.Kind != AssigneePerson && a.Kind != AssigneeRole {
		return fmt.Errorf("unknown kind %q", a.Kind)
	}
	if a.Ref == "" || len(a.Ref) > maxAssigneeRefLen {
		return fmt.Errorf("ref must contain 1 to %d bytes", maxAssigneeRefLen)
	}
	return nil
}

func (w WorkingHours) validate() error {
	return QuietHours{StartMinute: w.StartMinute, EndMinute: w.EndMinute, TimeZone: w.TimeZone, Days: w.Days}.validate()
}

// Contains reports whether t falls inside the working hours. Unlike quiet
// hours, a day not listed in Days is outside working hours entirely.
func (w WorkingHours) Contains(t time.Time) bool {
	loc, err := time.LoadLocation(w.TimeZone)
	if err != nil {
		return false
	}
	t = t.In(loc)
	mins := t.Hour()*60 + t.Minute()
	day := t.Weekday()
	// A window running past midnight belongs to the day it opened.
	if w.StartMinute > w.EndMinute && mins < w.EndMinute {
		day = (day + 6) % 7
	}
	if len(w.Days) > 0 && !slices.Contains(w.Days, day) {
		return false
	}
	if w.StartMinute <= w.EndMinute {
		return mins >= w.StartMinute && mins < w.EndMinute
	}
	return mins >= w.StartMinute || mins < w.EndMinute
}

// NextOpen returns t when it is inside the working hours, otherwise the next
// instant that is. The bool is false for a window that never opens.
func (w WorkingHours) NextOpen(t time.Time) (time.Time, bool) {
	if w.Contains(t) {
		return t, true
	}
	loc, err := time.LoadLocation(w.TimeZone)
	if err != nil || w.StartMinute == w.EndMinute {
		return time.Time{}, false
	}
	local := t.In(loc)
	for day := 0; day <= 8; day++ {
		d := local.AddDate(0, 0, day)
		start := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc).Add(time.Duration(w.StartMinute) * time.Minute)
		if !start.After(t) {
			continue
		}
		if w.Contains(start) {
			return start, true
		}
	}
	return time.Time{}, false
}
