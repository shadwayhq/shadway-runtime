package rules

import (
	"slices"
	"time"
)

// Known is a fact the runtime may not be able to establish.
type Known int8

const (
	// Unknown is a fact the runtime could not establish. Rules read it as
	// possibly true, so an unknown never lets a change slip past a rule.
	Unknown Known = iota
	Yes
	No
)

// maybe reports whether k might be true.
func (k Known) maybe() bool { return k != No }

// Person is someone a change reaches.
type Person struct {
	// Address is the canonical email address or E.164 phone number.
	Address string `json:"address"`
	// Outside is whether the person is outside the workspace.
	Outside Known `json:"outside"`
	// FirstTime is whether Shadway has never contacted them before.
	FirstTime Known `json:"first_time"`
	// Zones are the IANA time zones they may be in. Empty when unknown.
	Zones []string `json:"zones,omitempty"`
	// Lists are the company lists their email domain is on. A person with no
	// known email domain is on none: a list names companies by domain, and
	// reading every unknown as a match would stop every call and text.
	Lists []string `json:"lists,omitempty"`
}

// Money is an amount in minor units of Currency.
type Money struct {
	Minor    int64  `json:"minor"`
	Currency string `json:"currency"`
}

// Job is the job a change is made for.
type Job struct {
	OwnerID string `json:"owner_id,omitempty"`
	// Teams are the teams the job belongs to.
	Teams []string `json:"teams,omitempty"`
	// Due is the job's due date, if it has one.
	Due *time.Time `json:"due,omitempty"`
}

// Facts are what the runtime established about one change.
type Facts struct {
	// App is the connector id, or email, sms or phone for Shadway's own.
	App        string     `json:"app"`
	Activities []Activity `json:"activities"`
	People     []Person   `json:"people,omitempty"`
	// PeopleUnknown is set when the change reaches people the runtime cannot
	// name; rules about who a change reaches then match.
	PeopleUnknown bool `json:"people_unknown,omitempty"`
	// Calendars are the emails of the calendars the change writes to.
	// CalendarUnknown is set when one could not be resolved to a person.
	Calendars       []string `json:"calendars,omitempty"`
	CalendarUnknown bool     `json:"calendar_unknown,omitempty"`
	// Start is when the event the change books or moves starts.
	Start *time.Time `json:"start,omitempty"`
	// Amount is the money the change moves; nil when it declares none.
	Amount *Money `json:"amount,omitempty"`
	Job    Job    `json:"job"`
	// At is when the change would happen.
	At time.Time `json:"at"`
}

// Ruling is what the rules decide for a change.
type Ruling struct {
	// Outcome is empty when the change runs.
	Outcome Outcome
	// Rule is the rule that decided; nil when the change runs.
	Rule *Rule
	// Until is when a change held by a waiting never rule may go ahead. It is
	// zero for any other ruling.
	Until time.Time
}

// Runs reports whether the change goes ahead now.
func (r Ruling) Runs() bool { return r.Outcome == "" }

// Waits reports whether the change is held until r.Until.
func (r Ruling) Waits() bool { return r.Outcome == Never && !r.Until.IsZero() }

// waitHorizon bounds the search for a time a waiting rule allows. A window
// that opens on no day within it is treated as never opening.
const waitHorizon = 8 * 24 * time.Hour

// Decide applies rules to a change. A never rule beats an ask rule; among
// never rules, one that refuses beats one that waits, and the waits combine
// to the latest time any of them allows. Among ask rules, the first in order
// decides, so a workspace's order is its tie-break.
func Decide(rules []Rule, f Facts) Ruling {
	var (
		ask, wait *Rule
		until     time.Time
	)
	for i := range rules {
		r := &rules[i]
		if r.Off || !r.Matches(f) {
			continue
		}
		switch {
		case r.Outcome == Never && r.Instead == InsteadWait:
			t, ok := r.allowedFrom(f)
			if !ok {
				// No time it allows can be worked out, so waiting would be
				// forever: refuse instead.
				return Ruling{Outcome: Never, Rule: r}
			}
			if wait == nil || t.After(until) {
				until = t
			}
			if wait == nil {
				wait = r
			}
		case r.Outcome == Never:
			return Ruling{Outcome: Never, Rule: r}
		case ask == nil:
			ask = r
		}
	}
	switch {
	case wait != nil:
		return Ruling{Outcome: Never, Rule: wait, Until: until}
	case ask != nil:
		return Ruling{Outcome: Ask, Rule: ask}
	}
	return Ruling{}
}

// Matches reports whether r covers the change.
func (r Rule) Matches(f Facts) bool {
	if !r.Scope.covers(f.Job) {
		return false
	}
	if len(r.Apps) > 0 && !slices.Contains(r.Apps, f.App) {
		return false
	}
	if !r.coversActivity(f) {
		return false
	}
	return r.Conditions.hold(f)
}

func (s Scope) covers(j Job) bool {
	if len(s.People) == 0 && len(s.Teams) == 0 {
		return true
	}
	if slices.Contains(s.People, j.OwnerID) {
		return true
	}
	return slices.ContainsFunc(j.Teams, func(t string) bool { return slices.Contains(s.Teams, t) })
}

func (r Rule) coversActivity(f Facts) bool {
	for _, a := range r.Activities {
		if a == Contact && reachesPeople(f) {
			return true
		}
		if slices.Contains(f.Activities, a) {
			return true
		}
	}
	return false
}

func reachesPeople(f Facts) bool {
	if len(f.People) == 0 && !f.PeopleUnknown {
		return false
	}
	return slices.ContainsFunc(f.Activities, func(a Activity) bool { return slices.Contains(reaching, a) })
}

func (c Conditions) hold(f Facts) bool {
	if c.AfterJobDue && !afterDue(f) {
		return false
	}
	if len(c.OnCalendarsOf) > 0 && !onCalendars(c.OnCalendarsOf, f) {
		return false
	}
	if c.Outside != nil && !outsideHours(*c.Outside, f) {
		return false
	}
	if c.Reaching != nil && !reachingHolds(*c.Reaching, f) {
		return false
	}
	if c.Amount != nil && !amountHolds(*c.Amount, f) {
		return false
	}
	return true
}

// afterDue reads the event's start, or when the change happens if it books
// nothing. A job with no due date has nothing to be after.
func afterDue(f Facts) bool {
	if f.Job.Due == nil {
		return false
	}
	t := f.At
	if f.Start != nil {
		t = *f.Start
	}
	return t.After(*f.Job.Due)
}

func onCalendars(people []string, f Facts) bool {
	if f.CalendarUnknown {
		return true
	}
	if slices.ContainsFunc(f.Calendars, func(c string) bool { return slices.Contains(people, c) }) {
		return true
	}
	// An invite lands on the invitee's calendar.
	invites := slices.ContainsFunc(f.Activities, func(a Activity) bool { return a == Book || a == Reschedule })
	return invites && slices.ContainsFunc(f.People, func(p Person) bool { return slices.Contains(people, p.Address) })
}

func outsideHours(h Hours, f Facts) bool {
	t := f.At
	if h.Of == HoursOfEvent {
		if f.Start == nil {
			return true
		}
		t = *f.Start
	}
	zones := h.zones(f)
	if len(zones) == 0 {
		return true
	}
	for _, z := range zones {
		loc, err := time.LoadLocation(z)
		if err != nil || !h.inside(t.In(loc)) {
			return true
		}
	}
	return false
}

// zones are the zones an hours condition is read in: its own, or every zone
// any reached person may be in. Nil when a reached person's zone is unknown.
func (h Hours) zones(f Facts) []string {
	if h.TimeZone != "" {
		return []string{h.TimeZone}
	}
	if f.PeopleUnknown {
		return nil
	}
	var out []string
	for _, p := range f.People {
		if len(p.Zones) == 0 {
			return nil
		}
		for _, z := range p.Zones {
			if !slices.Contains(out, z) {
				out = append(out, z)
			}
		}
	}
	return out
}

// inside reports whether local wall-clock time t is in the window. A window
// whose end is before its start runs past midnight.
func (h Hours) inside(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	if h.StartMinute < h.EndMinute {
		return m >= h.StartMinute && m < h.EndMinute
	}
	return m >= h.StartMinute || m < h.EndMinute
}

// allowedFrom is the first moment at or after f.At that the rule's hours
// allow in every zone it reads. It reports false when the zones are unknown
// or the window does not open everywhere within waitHorizon.
func (r Rule) allowedFrom(f Facts) (time.Time, bool) {
	h := r.Conditions.Outside
	if h == nil || h.Of != HoursOfNow {
		return time.Time{}, false
	}
	zones := h.zones(f)
	if len(zones) == 0 {
		return time.Time{}, false
	}
	locs := make([]*time.Location, 0, len(zones))
	for _, z := range zones {
		loc, err := time.LoadLocation(z)
		if err != nil {
			return time.Time{}, false
		}
		locs = append(locs, loc)
	}
	allowed := func(t time.Time) bool {
		for _, loc := range locs {
			if !h.inside(t.In(loc)) {
				return false
			}
		}
		return true
	}
	if allowed(f.At) {
		return f.At, true
	}
	// The answer is the opening of the window in some zone, so try each
	// zone's openings in time order.
	var candidates []time.Time
	for _, loc := range locs {
		local := f.At.In(loc)
		midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
		for d := range 9 {
			open := midnight.AddDate(0, 0, d).Add(time.Duration(h.StartMinute) * time.Minute)
			if open.After(f.At) && open.Sub(f.At) <= waitHorizon {
				candidates = append(candidates, open)
			}
		}
	}
	slices.SortFunc(candidates, func(a, b time.Time) int { return a.Compare(b) })
	for _, t := range candidates {
		if allowed(t) {
			// Kept in the zone whose window opened, so whoever reads it sees
			// the hour the rule names: 8:00 AM where the person is.
			return t, true
		}
	}
	return time.Time{}, false
}

// reachingHolds reads people the runtime cannot name as possibly outside
// and new, but on no company list, for the same reason a person with no known
// email domain is on none.
func reachingHolds(r Reaching, f Facts) bool {
	if f.PeopleUnknown {
		return len(r.Lists) == 0
	}
	return slices.ContainsFunc(f.People, func(p Person) bool {
		if r.Outside && !p.Outside.maybe() {
			return false
		}
		if r.FirstTime && !p.FirstTime.maybe() {
			return false
		}
		if len(r.Lists) > 0 && !slices.ContainsFunc(p.Lists, func(l string) bool { return slices.Contains(r.Lists, l) }) {
			return false
		}
		return true
	})
}

// amountHolds reads an unknown amount, or one in another currency, as
// possibly in the band.
func amountHolds(a Amount, f Facts) bool {
	if f.Amount == nil || f.Amount.Currency != a.Currency {
		return true
	}
	if a.Min != nil && f.Amount.Minor < *a.Min {
		return false
	}
	if a.Max != nil && f.Amount.Minor > *a.Max {
		return false
	}
	return true
}
