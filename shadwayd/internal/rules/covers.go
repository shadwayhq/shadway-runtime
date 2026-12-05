package rules

import (
	"reflect"
	"slices"
)

// Covers reports whether rule a makes rule b redundant: a does what b does,
// to every change b matches. People adding "ask before cancelling any
// meeting" are told it covers "ask before cancelling a meeting someone else
// set up". It is structural, so it answers no for rules that only overlap.
func Covers(a, b Rule) bool {
	if a.Outcome != b.Outcome {
		return false
	}
	switch a.Outcome {
	case Ask:
		if !reflect.DeepEqual(a.Answerer, b.Answerer) || !reflect.DeepEqual(a.Backup, b.Backup) {
			return false
		}
	case Never:
		if a.Instead != b.Instead {
			return false
		}
	}
	if !widerScope(a.Scope, b.Scope) || !widerList(a.Apps, b.Apps) {
		return false
	}
	for _, act := range b.Activities {
		if !slices.Contains(a.Activities, act) && !(slices.Contains(a.Activities, Contact) && slices.Contains(reaching, act)) {
			return false
		}
	}
	return weaker(a.Conditions, b.Conditions)
}

// widerScope reports whether every job b covers, a covers too.
func widerScope(a, b Scope) bool {
	if len(a.People)+len(a.Teams) == 0 {
		return true
	}
	if len(b.People)+len(b.Teams) == 0 {
		return false
	}
	return subset(b.People, a.People) && subset(b.Teams, a.Teams)
}

// widerList reports whether a list filter a admits everything b admits; an
// empty list admits everything.
func widerList(a, b []string) bool {
	if len(a) == 0 {
		return true
	}
	return len(b) > 0 && subset(b, a)
}

// weaker reports whether every condition a sets holds wherever b's do.
func weaker(a, b Conditions) bool {
	if a.AfterJobDue && !b.AfterJobDue {
		return false
	}
	if len(a.OnCalendarsOf) > 0 && !widerList(a.OnCalendarsOf, b.OnCalendarsOf) {
		return false
	}
	if a.Outside != nil && (b.Outside == nil || *a.Outside != *b.Outside) {
		return false
	}
	if ra := a.Reaching; ra != nil {
		rb := b.Reaching
		if rb == nil || (ra.Outside && !rb.Outside) || (ra.FirstTime && !rb.FirstTime) || !widerList(ra.Lists, rb.Lists) {
			return false
		}
	}
	if aa := a.Amount; aa != nil {
		ab := b.Amount
		if ab == nil || ab.Currency != aa.Currency {
			return false
		}
		if aa.Min != nil && (ab.Min == nil || *ab.Min < *aa.Min) {
			return false
		}
		if aa.Max != nil && (ab.Max == nil || *ab.Max > *aa.Max) {
			return false
		}
	}
	return true
}

func subset(small, big []string) bool {
	for _, s := range small {
		if !slices.Contains(big, s) {
			return false
		}
	}
	return true
}

// Shape is what an action can do, from its contract: the apps it uses, the
// kinds of change its steps make, whether it moves money and whether it
// reaches people. It decides which rules may apply to the action.
type Shape struct {
	Apps           []string
	EffectTypes    []string
	MovesMoney     bool
	ContactsPeople bool
}

// MayApply reports whether a rule could stop some run of an action with this
// shape. It reads the rule's apps and kinds of change only: conditions such
// as a due date or a recipient depend on the run.
func (r Rule) MayApply(s Shape) bool {
	if len(r.Apps) > 0 && !slices.ContainsFunc(r.Apps, func(a string) bool { return slices.Contains(s.Apps, a) }) {
		return false
	}
	// An effect type maps to every activity it can be: a create may be a
	// booking when the app is a calendar.
	var can []Activity
	for _, t := range s.EffectTypes {
		can = append(can, ActivitiesOf(t, false)...)
		can = append(can, ActivitiesOf(t, true)...)
	}
	if s.MovesMoney {
		can = append(can, Pay)
	}
	for _, a := range r.Activities {
		if slices.Contains(can, a) || (a == Contact && s.ContactsPeople) {
			return true
		}
	}
	return false
}

// CoversJob reports whether a rule covers jobs with this owner and teams.
func (r Rule) CoversJob(j Job) bool { return r.Scope.covers(j) }
