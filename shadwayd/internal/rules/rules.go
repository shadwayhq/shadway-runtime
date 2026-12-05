// Package rules decides a workspace's rules for one change Shadway is about
// to make: whether it runs, waits for someone's answer, waits until a time it
// is allowed, or does not happen at all.
//
// Shadway works on its own; a rule names the moments it stops. Rules are read
// live for every change, so a rule a person adds applies to jobs already
// running. Every rule is built from a closed set of fields the runtime can
// check from facts it derives itself (the app operation, its typed fields, the
// job, the workspace's contacts), never from the model's description of what
// it is doing. A sentence shown to people is rendered from those fields, so
// what a person reads is what the guard enforces.
package rules

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Outcome is what a rule does to a change it matches.
type Outcome string

const (
	// Ask holds the change until someone answers.
	Ask Outcome = "ask"
	// Never stops the change. The rule's Instead says what happens in its
	// place.
	Never Outcome = "never"
)

// Activity is a kind of change, in the terms people write rules in. A change
// has one or more; they are derived from the app operation's effect type and
// object, or from the built-in action.
type Activity string

const (
	// Book creates a calendar event.
	Book Activity = "book"
	// Reschedule changes a calendar event.
	Reschedule Activity = "reschedule"
	// Cancel cancels or deletes a calendar event.
	Cancel Activity = "cancel"
	// Message sends an email or a text.
	Message Activity = "message"
	// Call places a phone call.
	Call Activity = "call"
	// Contact is any change that reaches a person: a message, a call, an
	// invite, a share. A change never lists it; a rule naming it matches every
	// change that reaches someone.
	Contact Activity = "contact"
	// Share changes who can see or edit something.
	Share Activity = "share"
	// Delete deletes anything.
	Delete Activity = "delete"
	// Pay commits money.
	Pay Activity = "pay"
	// Agree signs or agrees to terms on the workspace's behalf: an
	// e-signature, a website step marked as agreeing, a commitment made on a
	// call. Agreeing inside an ordinary message is not detected.
	Agree Activity = "agree"
	// Create creates any other record.
	Create Activity = "create"
	// Change changes any other record.
	Change Activity = "change"
)

// Activities is every activity, in the order sentences list them.
var Activities = []Activity{Book, Reschedule, Cancel, Message, Call, Contact, Share, Delete, Pay, Agree, Create, Change}

// reaching are the activities that reach the people a change names.
var reaching = []Activity{Book, Reschedule, Cancel, Message, Call, Share, Agree}

// Instead is what a never rule does in place of the change.
type Instead string

const (
	// InsteadWait holds the change until a time the rule allows. Only a rule
	// whose condition is the time of day can say it; any other never rule
	// would wait forever.
	InsteadWait Instead = "wait"
	// InsteadSkip refuses the change, and the job owner is told.
	InsteadSkip Instead = "skip"
)

// AnswererKind is who answers an ask.
type AnswererKind string

const (
	// AnswererJobOwner is the person who started the job.
	AnswererJobOwner AnswererKind = "job_owner"
	// AnswererPerson is one person, by user id.
	AnswererPerson AnswererKind = "person"
	// AnswererTeam is anyone on a team (a workspace role); the first answer
	// counts.
	AnswererTeam AnswererKind = "team"
)

// Answerer is who answers an ask.
type Answerer struct {
	Kind AnswererKind `json:"kind"`
	// Ref is the user id or team id. Empty for the job owner.
	Ref string `json:"ref,omitempty"`
}

// HoursOf says whose time an hours condition reads.
type HoursOf string

const (
	// HoursOfEvent reads the start of the event the change books or moves.
	HoursOfEvent HoursOf = "event"
	// HoursOfNow reads the moment the change would happen.
	HoursOfNow HoursOf = "now"
)

// Hours matches a change outside a daily window: StartMinute inclusive to
// EndMinute exclusive, minutes after local midnight. TimeZone is an IANA zone;
// empty means each reached person's own zone.
type Hours struct {
	Of          HoursOf `json:"of"`
	StartMinute int     `json:"start_minute"`
	EndMinute   int     `json:"end_minute"`
	TimeZone    string  `json:"time_zone,omitempty"`
}

// Reaching matches a change by the people it reaches. Every field set must
// hold for one person.
type Reaching struct {
	// Outside matches someone outside the workspace.
	Outside bool `json:"outside,omitempty"`
	// FirstTime matches someone Shadway has not contacted before.
	FirstTime bool `json:"first_time,omitempty"`
	// Lists matches someone whose email domain is on one of these company
	// lists, by list id.
	Lists []string `json:"lists,omitempty"`
}

func (r Reaching) zero() bool { return !r.Outside && !r.FirstTime && len(r.Lists) == 0 }

// Amount matches a change by the money it moves, inclusive, in minor units of
// Currency.
type Amount struct {
	Currency string `json:"currency"`
	Min      *int64 `json:"min,omitempty"`
	Max      *int64 `json:"max,omitempty"`
}

// Conditions narrow a rule. Every condition set must hold.
type Conditions struct {
	// AfterJobDue matches an event that starts after the job's due date.
	AfterJobDue bool `json:"after_job_due,omitempty"`
	// OnCalendarsOf matches a change to an event on any of these people's
	// calendars, by email: written to their calendar, or inviting them.
	OnCalendarsOf []string `json:"on_calendars_of,omitempty"`
	// Outside matches a change outside these hours.
	Outside  *Hours    `json:"outside_hours,omitempty"`
	Reaching *Reaching `json:"reaching,omitempty"`
	Amount   *Amount   `json:"amount,omitempty"`
}

// Scope is whose jobs a rule applies to. Empty applies to every job.
type Scope struct {
	// People are user ids; their jobs are the ones they start.
	People []string `json:"people,omitempty"`
	// Teams are team ids.
	Teams []string `json:"teams,omitempty"`
}

// Rule is one workspace rule.
type Rule struct {
	ID      string  `json:"id"`
	Outcome Outcome `json:"outcome"`
	// Activities are the kinds of change the rule covers; it matches a change
	// that has any of them.
	Activities []Activity `json:"activities"`
	// Apps narrows the rule to changes in these apps (connector ids, or
	// email, sms and phone for Shadway's own). Empty means any app.
	Apps       []string   `json:"apps,omitempty"`
	Conditions Conditions `json:"conditions,omitzero"`
	Scope      Scope      `json:"scope,omitzero"`
	// Answerer and Backup are set on ask rules only. The backup is asked when
	// the answerer has not answered in time to act.
	Answerer *Answerer `json:"answerer,omitempty"`
	Backup   *Answerer `json:"backup,omitempty"`
	// Instead and Note are set on never rules only. Note is told to the job,
	// such as "Archive them instead".
	Instead Instead `json:"instead,omitempty"`
	Note    string  `json:"note,omitempty"`
	// Off keeps a rule without applying it, so a person can pause one and
	// turn it back on as it was.
	Off bool `json:"off,omitempty"`
}

// Validation bounds.
const (
	maxRules     = 200
	maxListItems = 50
	maxNoteRunes = 300
)

// Validate reports the first problem that would stop the guard enforcing r
// as written.
func (r Rule) Validate() error {
	if r.ID == "" {
		return errors.New("a rule needs an id")
	}
	if len(r.Activities) == 0 {
		return errors.New("say which kinds of change the rule covers")
	}
	for _, a := range r.Activities {
		if !slices.Contains(Activities, a) {
			return fmt.Errorf("unknown kind of change %q", a)
		}
	}
	for _, list := range [][]string{r.Apps, r.Conditions.OnCalendarsOf, r.Scope.People, r.Scope.Teams} {
		if len(list) > maxListItems {
			return fmt.Errorf("at most %d entries in a list", maxListItems)
		}
	}
	switch r.Outcome {
	case Ask:
		if r.Answerer == nil {
			return errors.New("an ask rule needs someone to answer")
		}
		if err := r.Answerer.validate(); err != nil {
			return err
		}
		if r.Backup != nil {
			if err := r.Backup.validate(); err != nil {
				return fmt.Errorf("backup: %w", err)
			}
			if *r.Backup == *r.Answerer {
				return errors.New("the backup must be someone other than who answers first")
			}
		}
		if r.Instead != "" || r.Note != "" {
			return errors.New("only a never rule says what happens instead")
		}
	case Never:
		if r.Answerer != nil || r.Backup != nil {
			return errors.New("a never rule has no one to answer")
		}
		switch r.Instead {
		case InsteadSkip:
		case InsteadWait:
			if h := r.Conditions.Outside; h == nil || h.Of != HoursOfNow {
				return errors.New("only a rule about the time of day can wait until it's allowed")
			}
		default:
			return fmt.Errorf("say what Shadway does instead: %q or %q", InsteadWait, InsteadSkip)
		}
		if len([]rune(r.Note)) > maxNoteRunes {
			return fmt.Errorf("the note must be at most %d characters", maxNoteRunes)
		}
	default:
		return fmt.Errorf("unknown outcome %q", r.Outcome)
	}
	return r.Conditions.validate()
}

func (a Answerer) validate() error {
	switch a.Kind {
	case AnswererJobOwner:
		if a.Ref != "" {
			return errors.New("the job owner is not named")
		}
	case AnswererPerson, AnswererTeam:
		if a.Ref == "" {
			return fmt.Errorf("name the %s who answers", a.Kind)
		}
	default:
		return fmt.Errorf("unknown answerer %q", a.Kind)
	}
	return nil
}

func (c Conditions) validate() error {
	if h := c.Outside; h != nil {
		if h.Of != HoursOfEvent && h.Of != HoursOfNow {
			return fmt.Errorf("unknown hours %q", h.Of)
		}
		if h.StartMinute < 0 || h.StartMinute >= 24*60 || h.EndMinute < 0 || h.EndMinute > 24*60 || h.StartMinute == h.EndMinute {
			return errors.New("hours must be a window within one day")
		}
		if h.TimeZone != "" {
			if _, err := time.LoadLocation(h.TimeZone); err != nil {
				return fmt.Errorf("unknown time zone %q", h.TimeZone)
			}
		}
	}
	if r := c.Reaching; r != nil && r.zero() {
		return errors.New("say who the rule is about reaching")
	}
	if a := c.Amount; a != nil {
		if len(a.Currency) != 3 || strings.ToLower(a.Currency) != a.Currency {
			return errors.New("an amount needs a lowercase three-letter currency")
		}
		if a.Min == nil && a.Max == nil {
			return errors.New("an amount needs a minimum, a maximum or both")
		}
		if (a.Min != nil && *a.Min < 0) || (a.Max != nil && *a.Max < 0) || (a.Min != nil && a.Max != nil && *a.Min > *a.Max) {
			return errors.New("an amount's minimum must be at most its maximum, and neither negative")
		}
	}
	return nil
}

// ValidateSet checks a workspace's whole set of rules.
func ValidateSet(rules []Rule) error {
	if len(rules) > maxRules {
		return fmt.Errorf("at most %d rules", maxRules)
	}
	seen := make(map[string]bool, len(rules))
	for _, r := range rules {
		if seen[r.ID] {
			return fmt.Errorf("rule %s is listed twice", r.ID)
		}
		seen[r.ID] = true
		if err := r.Validate(); err != nil {
			return fmt.Errorf("rule %s: %w", r.ID, err)
		}
	}
	return nil
}
