package rules

import (
	"fmt"
	"slices"
	"strings"
)

// Namer turns the ids and addresses a rule holds into the names people know.
// A name it cannot find comes back as the id itself.
type Namer interface {
	Workspace() string
	Person(userID string) string
	// Email names the person with an email address ("Maya Chen").
	Email(address string) string
	Team(teamID string) string
	List(listID string) string
	App(app string) string
}

// activityPhrase is how each activity reads after "Ask before" (the -ing
// form) and after "Never".
var activityPhrase = map[Activity][2]string{
	Book:       {"booking anything", "book anything"},
	Reschedule: {"moving a meeting", "move a meeting"},
	Cancel:     {"cancelling a meeting", "cancel a meeting"},
	Message:    {"messaging anyone", "message anyone"},
	Call:       {"calling anyone", "call anyone"},
	Contact:    {"contacting someone", "contact anyone"},
	Share:      {"sharing anything", "share anything"},
	Delete:     {"deleting anything", "delete anything"},
	Pay:        {"paying anything", "pay anything"},
	Agree:      {"signing or agreeing to anything", "sign or agree to anything"},
	Create:     {"creating anything", "create anything"},
	Change:     {"changing anything", "change anything"},
}

// PartKind says what a part of a rule's sentence stands for, so a person can
// pick that part and change it.
type PartKind string

const (
	// PartText is fixed wording.
	PartText PartKind = ""
	// PartOutcome is "Ask" or "Never".
	PartOutcome PartKind = "outcome"
	// PartActivity is the kinds of change.
	PartActivity PartKind = "activity"
	// PartReaching, PartApps, PartCalendars, PartAfterDue, PartHours and
	// PartAmount are the conditions, one part each.
	PartReaching  PartKind = "reaching"
	PartApps      PartKind = "apps"
	PartCalendars PartKind = "calendars"
	PartAfterDue  PartKind = "after_due"
	PartHours     PartKind = "hours"
	PartAmount    PartKind = "amount"
)

// Part is one run of a rule's sentence.
type Part struct {
	Text string   `json:"text"`
	Kind PartKind `json:"kind,omitempty"`
}

// Sentence renders the rule the way people read it, from its fields alone:
// "Ask before booking anything after a job's due date." Who answers and whose
// jobs it covers are shown beside it; see AnswererText and ScopeText.
func Sentence(r Rule, n Namer) string {
	var b strings.Builder
	for _, p := range SentenceParts(r, n) {
		b.WriteString(p.Text)
	}
	return b.String()
}

// SentenceParts is Sentence split at the parts a person can change. Joined,
// the parts are exactly Sentence.
func SentenceParts(r Rule, n Namer) []Part {
	form := 0
	parts := []Part{{Text: "Ask", Kind: PartOutcome}, {Text: " before "}}
	if r.Outcome == Never {
		form = 1
		parts = []Part{{Text: "Never", Kind: PartOutcome}, {Text: " "}}
	}
	what := make([]string, 0, len(r.Activities))
	for _, a := range Activities {
		if slices.Contains(r.Activities, a) {
			what = append(what, activityPhrase[a][form])
		}
	}
	parts = append(parts, Part{Text: joinOr(what), Kind: PartActivity})
	if len(r.Activities) == 1 && r.Activities[0] == Agree {
		parts = append(parts, Part{Text: fmt.Sprintf(" on %s's behalf", n.Workspace())})
	}
	// Each condition reads " <phrase>"; the leading space stays plain text so
	// only the words are picked.
	cond := func(kind PartKind, phrase string) {
		parts = append(parts, Part{Text: " "}, Part{Text: strings.TrimPrefix(phrase, " "), Kind: kind})
	}
	c := r.Conditions
	if rc := c.Reaching; rc != nil {
		cond(PartReaching, reachingPhrase(*rc, n))
	}
	if len(r.Apps) > 0 {
		apps := make([]string, len(r.Apps))
		for i, a := range r.Apps {
			apps[i] = n.App(a)
		}
		cond(PartApps, "in "+joinOr(apps))
	}
	if len(c.OnCalendarsOf) > 0 {
		people := make([]string, len(c.OnCalendarsOf))
		for i, e := range c.OnCalendarsOf {
			people[i] = n.Email(e) + "'s"
		}
		cond(PartCalendars, "on "+joinOr(people)+" calendar")
	}
	if c.AfterJobDue {
		cond(PartAfterDue, "after a job's due date")
	}
	if h := c.Outside; h != nil {
		// Only the hours are picked; whose time zone stays plain wording.
		window, zone := hoursWords(*h)
		cond(PartHours, window)
		if zone != "" {
			parts = append(parts, Part{Text: " " + zone})
		}
	}
	if a := c.Amount; a != nil {
		cond(PartAmount, amountPhrase(*a))
	}
	return append(parts, Part{Text: "."})
}

func reachingPhrase(r Reaching, n Namer) string {
	var b strings.Builder
	if r.Outside {
		b.WriteString(" outside " + n.Workspace())
	}
	if len(r.Lists) > 0 {
		lists := make([]string, len(r.Lists))
		for i, l := range r.Lists {
			lists[i] = n.List(l)
		}
		b.WriteString(" at a company on " + joinOr(lists))
	}
	if r.FirstTime {
		b.WriteString(" for the first time")
	}
	return b.String()
}

// hoursWords is an hours condition as its window ("before 8:00 or after
// 20:00") and whose time it reads ("in their time zone"), which may be empty.
func hoursWords(h Hours) (window, zone string) {
	switch {
	case h.TimeZone != "":
		zone = h.TimeZone + " time"
	case h.Of == HoursOfNow:
		zone = "in their time zone"
	}
	if h.Of == HoursOfNow {
		// A window that runs to midnight has no "after", and one from
		// midnight has no "before"; "or after 24:00" reads as a mistake.
		switch {
		case h.EndMinute >= minutesPerDay:
			return "before " + clock(h.StartMinute), zone
		case h.StartMinute == 0:
			return "after " + clock(h.EndMinute), zone
		}
		return "before " + clock(h.StartMinute) + " or after " + clock(h.EndMinute), zone
	}
	return "outside " + clock(h.StartMinute) + " to " + clock(h.EndMinute), zone
}

const minutesPerDay = 24 * 60

func clock(minute int) string {
	if minute == 0 || minute >= minutesPerDay {
		return "midnight"
	}
	return fmt.Sprintf("%d:%02d", minute/60, minute%60)
}

func amountPhrase(a Amount) string {
	switch {
	case a.Min != nil && a.Max != nil:
		return " from " + FormatMoney(*a.Min, a.Currency) + " to " + FormatMoney(*a.Max, a.Currency)
	case a.Min != nil:
		return " of " + FormatMoney(*a.Min, a.Currency) + " or more"
	default:
		return " up to " + FormatMoney(*a.Max, a.Currency)
	}
}

// FormatMoney renders minor units the way a rule reads them: £1,000 rather
// than 1000.00 GBP. Whole amounts drop the pence.
func FormatMoney(minor int64, currency string) string {
	symbol, suffix := map[string]string{"usd": "$", "gbp": "£", "eur": "€"}[currency], ""
	if symbol == "" {
		suffix = " " + strings.ToUpper(currency)
	}
	major, cents := minor/100, minor%100
	s := groupThousands(major)
	if cents != 0 {
		s += fmt.Sprintf(".%02d", cents)
	}
	return symbol + s + suffix
}

func groupThousands(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// InsteadText says what a never rule does in place of the change: "Waits
// until 8:00 their time instead."
func InsteadText(r Rule) string {
	if r.Outcome != Never {
		return ""
	}
	if r.Note != "" {
		return r.Note
	}
	if r.Instead == InsteadWait && r.Conditions.Outside != nil {
		h := r.Conditions.Outside
		zone := "their time"
		if h.TimeZone != "" {
			zone = h.TimeZone + " time"
		}
		return "Waits until " + clock(h.StartMinute) + " " + zone + " instead."
	}
	return "Skips it and tells the job owner instead."
}

// AnswererText names who answers an ask rule: "Job owner", "Maya Chen",
// "Anyone on Legal".
func AnswererText(a Answerer, n Namer) string {
	switch a.Kind {
	case AnswererJobOwner:
		return "Job owner"
	case AnswererTeam:
		return "Anyone on " + n.Team(a.Ref)
	default:
		return n.Person(a.Ref)
	}
}

// ScopeText says whose jobs a rule covers, or "" for everyone's: "Only Marcus
// Hill's jobs".
func ScopeText(s Scope, n Namer) string {
	var who []string
	for _, p := range s.People {
		who = append(who, n.Person(p)+"'s")
	}
	for _, t := range s.Teams {
		who = append(who, "the "+n.Team(t)+" team's")
	}
	if len(who) == 0 {
		return ""
	}
	return "Only " + joinOr(who) + " jobs"
}

func joinOr(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	default:
		return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
	}
}
