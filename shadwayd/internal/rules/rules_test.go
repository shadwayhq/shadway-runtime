package rules

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

var (
	monday9 = time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	owner   = &Answerer{Kind: AnswererJobOwner}
)

func TestValidate(t *testing.T) {
	t.Parallel()

	base := Rule{ID: "rul_1", Outcome: Ask, Activities: []Activity{Book}, Answerer: owner}
	cases := []struct {
		name    string
		edit    func(*Rule)
		wantErr string
	}{
		{name: "valid ask", edit: func(*Rule) {}},
		{name: "no activities", edit: func(r *Rule) { r.Activities = nil }, wantErr: "kinds of change"},
		{name: "unknown activity", edit: func(r *Rule) { r.Activities = []Activity{"fly"} }, wantErr: "unknown kind"},
		{name: "ask with no answerer", edit: func(r *Rule) { r.Answerer = nil }, wantErr: "someone to answer"},
		{name: "person with no ref", edit: func(r *Rule) { r.Answerer = &Answerer{Kind: AnswererPerson} }, wantErr: "name the person"},
		{name: "backup same as answerer", edit: func(r *Rule) { r.Backup = owner }, wantErr: "someone other"},
		{name: "ask with instead", edit: func(r *Rule) { r.Instead = InsteadSkip }, wantErr: "only a never rule"},
		{
			name:    "never that waits without hours",
			edit:    func(r *Rule) { r.Outcome, r.Answerer, r.Instead = Never, nil, InsteadWait },
			wantErr: "time of day",
		},
		{
			name:    "never with an answerer",
			edit:    func(r *Rule) { r.Outcome, r.Instead = Never, InsteadSkip },
			wantErr: "no one to answer",
		},
		{
			name:    "empty window",
			edit:    func(r *Rule) { r.Conditions.Outside = &Hours{Of: HoursOfEvent, StartMinute: 540, EndMinute: 540} },
			wantErr: "window within one day",
		},
		{
			name: "bad zone",
			edit: func(r *Rule) {
				r.Conditions.Outside = &Hours{Of: HoursOfEvent, StartMinute: 540, EndMinute: 1080, TimeZone: "Mars/Base"}
			},
			wantErr: "unknown time zone",
		},
		{name: "empty reaching", edit: func(r *Rule) { r.Conditions.Reaching = &Reaching{} }, wantErr: "who the rule"},
		{
			name:    "inverted amount",
			edit:    func(r *Rule) { r.Conditions.Amount = &Amount{Currency: "gbp", Min: ptr[int64](10), Max: ptr[int64](5)} },
			wantErr: "at most its maximum",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := base
			tc.edit(&r)
			err := r.Validate()
			if tc.wantErr == "" {
				tNoErr(t, err)
				return
			}
			tOKNow(t, err != nil, "expected an error")
			tHas(t, err.Error(), tc.wantErr)
		})
	}
}

func TestStarterRulesAreValid(t *testing.T) {
	t.Parallel()
	rules := Starter("org_1", "live")
	tNoErr(t, ValidateSet(rules))
	tEq(t, rules, Starter("org_1", "live"), "starter ids are stable")
	tNe(t, rules[0].ID, Starter("org_2", "live")[0].ID)
}

func TestSentenceParts(t *testing.T) {
	t.Parallel()
	r := Rule{
		Outcome: Ask, Activities: []Activity{Book, Reschedule},
		Conditions: Conditions{OnCalendarsOf: []string{"maya@acme.com"}, AfterJobDue: true},
	}
	want := []Part{
		{Text: "Ask", Kind: PartOutcome}, {Text: " before "}, {Text: "booking anything or moving a meeting", Kind: PartActivity},
		{Text: " "}, {Text: "on Maya's calendar", Kind: PartCalendars},
		{Text: " "}, {Text: "after a job's due date", Kind: PartAfterDue}, {Text: "."},
	}
	got := SentenceParts(r, names{})
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("parts:\nwant %+v\ngot  %+v", want, got)
	}
	// Joined, the parts are the sentence, for every starter rule too.
	for _, r := range append(Starter("org_1", "live"), r) {
		var b strings.Builder
		for _, p := range SentenceParts(r, names{}) {
			b.WriteString(p.Text)
		}
		tEq(t, Sentence(r, names{}), b.String())
	}
}

func TestDecideSkipsRulesThatAreOff(t *testing.T) {
	t.Parallel()
	r := Rule{ID: "rul_pay", Outcome: Never, Activities: []Activity{Pay}, Instead: InsteadSkip}
	f := Facts{Activities: []Activity{Pay}}
	if got := Decide([]Rule{r}, f); got.Outcome != Never {
		t.Fatal("the rule should refuse while on")
	}
	r.Off = true
	if !Decide([]Rule{r}, f).Runs() {
		t.Fatal("a rule that is off should not apply")
	}
}

func TestDecide(t *testing.T) {
	t.Parallel()

	due := time.Date(2026, 10, 17, 23, 59, 0, 0, time.UTC)
	job := Job{OwnerID: "usr_alex", Teams: []string{"rol_people"}, Due: &due}
	afterDue := Rule{ID: "rul_due", Outcome: Ask, Activities: []Activity{Book}, Conditions: Conditions{AfterJobDue: true}, Answerer: owner}
	maya := Rule{
		ID: "rul_maya", Outcome: Ask, Activities: []Activity{Book, Reschedule},
		Conditions: Conditions{OnCalendarsOf: []string{"maya@acme.com"}}, Answerer: &Answerer{Kind: AnswererPerson, Ref: "usr_maya"},
	}
	firstContact := Rule{
		ID: "rul_first", Outcome: Ask, Activities: []Activity{Contact},
		Conditions: Conditions{Reaching: &Reaching{Outside: true, FirstTime: true}}, Answerer: owner,
		Scope: Scope{People: []string{"usr_marcus"}},
	}
	competitors := Rule{
		ID: "rul_comp", Outcome: Never, Activities: []Activity{Message}, Instead: InsteadSkip,
		Conditions: Conditions{Reaching: &Reaching{Lists: []string{"lst_competitors"}}},
	}
	callHours := Starter("org_1", "live")[5]
	finance := Rule{
		ID: "rul_fin", Outcome: Ask, Activities: []Activity{Pay}, Answerer: &Answerer{Kind: AnswererTeam, Ref: "rol_finance"},
		Conditions: Conditions{Amount: &Amount{Currency: "gbp", Min: ptr[int64](100_000), Max: ptr[int64](1_000_000)}},
	}
	all := []Rule{afterDue, maya, firstContact, competitors, callHours, finance}

	book := func(start time.Time, people ...Person) Facts {
		return Facts{App: "google_calendar", Activities: []Activity{Book}, People: people, Calendars: []string{"talent@acme.com"}, Start: &start, Job: job, At: monday9}
	}
	newYork := Person{Address: "+12125550100", Outside: Yes, FirstTime: Yes, Zones: []string{"America/New_York"}}

	cases := []struct {
		name      string
		facts     Facts
		wantRule  string
		wantOut   Outcome
		wantUntil time.Time
	}{
		{name: "booking before the due date runs", facts: book(due.Add(-48 * time.Hour))},
		{name: "booking after the due date asks", facts: book(due.Add(72 * time.Hour)), wantRule: "rul_due", wantOut: Ask},
		{
			name:     "inviting Maya asks Maya",
			facts:    book(due.Add(-48*time.Hour), Person{Address: "maya@acme.com", Outside: No, FirstTime: No}),
			wantRule: "rul_maya", wantOut: Ask,
		},
		{
			name: "an unresolved calendar counts as Maya's",
			facts: Facts{
				App: "google_calendar", Activities: []Activity{Reschedule}, CalendarUnknown: true,
				Start: ptr(due.Add(-time.Hour)), Job: job, At: monday9,
			},
			wantRule: "rul_maya", wantOut: Ask,
		},
		{
			name:  "a rule scoped to Marcus skips other people's jobs",
			facts: Facts{App: "gmail", Activities: []Activity{Message}, People: []Person{{Address: "a@b.com", Outside: Yes, FirstTime: Yes}}, Job: job, At: monday9},
		},
		{
			name: "first contact in Marcus's job asks",
			facts: Facts{
				App: "gmail", Activities: []Activity{Message}, People: []Person{{Address: "a@b.com", Outside: Yes, FirstTime: Unknown}},
				Job: Job{OwnerID: "usr_marcus"}, At: monday9,
			},
			wantRule: "rul_first", wantOut: Ask,
		},
		{
			name: "a known contact runs",
			facts: Facts{
				App: "gmail", Activities: []Activity{Message}, People: []Person{{Address: "a@b.com", Outside: Yes, FirstTime: No}},
				Job: Job{OwnerID: "usr_marcus"}, At: monday9,
			},
		},
		{
			name: "a competitor is never messaged, even when an ask also matches",
			facts: Facts{
				App: "gmail", Activities: []Activity{Message},
				People: []Person{{Address: "x@rival.com", Outside: Yes, FirstTime: Yes, Lists: []string{"lst_competitors"}}},
				Job:    Job{OwnerID: "usr_marcus"}, At: monday9,
			},
			wantRule: "rul_comp", wantOut: Never,
		},
		{
			name: "a call at 5:00 New York time waits until 8:00 there",
			facts: Facts{
				App: "phone", Activities: []Activity{Call}, People: []Person{newYork},
				Job: Job{OwnerID: "usr_alex"}, At: monday9, // 05:00 in New York
			},
			wantRule: callHours.ID, wantOut: Never,
			wantUntil: time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "a call to someone whose zone is unknown is refused rather than held forever",
			facts: Facts{
				App: "phone", Activities: []Activity{Call}, People: []Person{{Address: "+999", Outside: Yes, FirstTime: No}},
				Job: Job{OwnerID: "usr_alex"}, At: monday9,
			},
			wantRule: callHours.ID, wantOut: Never,
		},
		{
			name: "a call inside hours runs",
			facts: Facts{
				App: "phone", Activities: []Activity{Call}, People: []Person{{Address: "+44", Outside: Yes, FirstTime: No, Zones: []string{"Europe/London"}}},
				Job: Job{OwnerID: "usr_alex"}, At: monday9,
			},
		},
		{
			name: "a message to people Shadway cannot name counts as first contact outside",
			facts: Facts{
				App: "browser", Activities: []Activity{Message}, PeopleUnknown: true,
				Job: Job{OwnerID: "usr_marcus"}, At: monday9,
			},
			wantRule: "rul_first", wantOut: Ask,
		},
		{
			name:     "a payment in the band asks Finance",
			facts:    Facts{App: "xero", Activities: []Activity{Pay}, Amount: &Money{Minor: 480_000, Currency: "gbp"}, Job: job, At: monday9},
			wantRule: "rul_fin", wantOut: Ask,
		},
		{
			name:  "a payment under the band runs",
			facts: Facts{App: "xero", Activities: []Activity{Pay}, Amount: &Money{Minor: 50_000, Currency: "gbp"}, Job: job, At: monday9},
		},
		{
			name:     "a payment with no amount asks",
			facts:    Facts{App: "xero", Activities: []Activity{Pay}, Job: job, At: monday9},
			wantRule: "rul_fin", wantOut: Ask,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Decide(all, tc.facts)
			tEq(t, tc.wantOut, got.Outcome)
			if tc.wantRule == "" {
				tNil(t, got.Rule)
				tOK(t, got.Runs())
				return
			}
			tOKNow(t, got.Rule != nil)
			tEq(t, tc.wantRule, got.Rule.ID)
			tEq(t, tc.wantUntil, got.Until.UTC())
		})
	}
}

func TestDecideWaitsForEveryZone(t *testing.T) {
	t.Parallel()
	r := Rule{
		ID: "rul_w", Outcome: Never, Activities: []Activity{Call}, Instead: InsteadWait,
		Conditions: Conditions{Outside: &Hours{Of: HoursOfNow, StartMinute: 8 * 60, EndMinute: 20 * 60}},
	}
	// 21:00 in London: London is closed until 8:00; Los Angeles opens at
	// 8:00 its time, which is 16:00 in London, when both are open.
	at := time.Date(2026, 10, 12, 20, 0, 0, 0, time.UTC)
	f := Facts{App: "phone", Activities: []Activity{Call}, At: at, People: []Person{
		{Address: "+44", Zones: []string{"Europe/London"}},
		{Address: "+1310", Zones: []string{"America/Los_Angeles"}},
	}}
	got := Decide([]Rule{r}, f)
	tOKNow(t, got.Waits())
	tEq(t, time.Date(2026, 10, 13, 15, 0, 0, 0, time.UTC), got.Until.UTC())
	// The wait reads in the zone that opened last: 8:00 AM in Los Angeles.
	tEq(t, "8:00 AM PDT", got.Until.Format("3:04 PM MST"))
}

type names struct{}

func (names) Workspace() string       { return "Acme" }
func (names) Person(id string) string { return map[string]string{"usr_marcus": "Marcus Hill"}[id] }
func (names) Email(a string) string   { return map[string]string{"maya@acme.com": "Maya"}[a] }
func (names) Team(id string) string {
	return map[string]string{"rol_sales": "Sales", "rol_legal": "Legal"}[id]
}
func (names) List(id string) string { return "the Competitors list" }
func (names) App(a string) string   { return strings.ToUpper(a[:1]) + a[1:] }

func TestSentence(t *testing.T) {
	t.Parallel()
	starter := Starter("org_1", "live")
	cases := []struct {
		name string
		rule Rule
		want string
	}{
		{name: "first contact", rule: starter[0], want: "Ask before contacting someone outside Acme for the first time."},
		{name: "agree", rule: starter[1], want: "Ask before signing or agreeing to anything on Acme's behalf."},
		{name: "call hours", rule: starter[5], want: "Never call anyone before 8:00 or after 20:00 in their time zone."},
		{
			name: "call hours to midnight",
			rule: Rule{Outcome: Never, Activities: []Activity{Call}, Conditions: Conditions{Outside: &Hours{Of: HoursOfNow, StartMinute: 540, EndMinute: 1440}}},
			want: "Never call anyone before 9:00 in their time zone.",
		},
		{
			name: "call hours from midnight",
			rule: Rule{Outcome: Never, Activities: []Activity{Call}, Conditions: Conditions{Outside: &Hours{Of: HoursOfNow, StartMinute: 0, EndMinute: 1260}}},
			want: "Never call anyone after 21:00 in their time zone.",
		},
		{
			name: "due date",
			rule: Rule{Outcome: Ask, Activities: []Activity{Book}, Conditions: Conditions{AfterJobDue: true}},
			want: "Ask before booking anything after a job's due date.",
		},
		{
			name: "calendar",
			rule: Rule{Outcome: Ask, Activities: []Activity{Book}, Conditions: Conditions{OnCalendarsOf: []string{"maya@acme.com"}}},
			want: "Ask before booking anything on Maya's calendar.",
		},
		{
			name: "event hours",
			rule: Rule{Outcome: Ask, Activities: []Activity{Book}, Conditions: Conditions{Outside: &Hours{Of: HoursOfEvent, StartMinute: 540, EndMinute: 1080, TimeZone: "Europe/London"}}},
			want: "Ask before booking anything outside 9:00 to 18:00 Europe/London time.",
		},
		{
			name: "competitors",
			rule: Rule{Outcome: Never, Activities: []Activity{Message}, Conditions: Conditions{Reaching: &Reaching{Lists: []string{"lst_c"}}}},
			want: "Never message anyone at a company on the Competitors list.",
		},
		{
			name: "money band",
			rule: Rule{Outcome: Ask, Activities: []Activity{Pay}, Conditions: Conditions{Amount: &Amount{Currency: "gbp", Min: ptr[int64](100_000), Max: ptr[int64](1_000_000)}}},
			want: "Ask before paying anything from £1,000 to £10,000.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tEq(t, tc.want, Sentence(tc.rule, names{}))
		})
	}
	tEq(t, "Only Marcus Hill's or the Sales team's jobs", ScopeText(Scope{People: []string{"usr_marcus"}, Teams: []string{"rol_sales"}}, names{}))
	tEq(t, "Anyone on Legal", AnswererText(Answerer{Kind: AnswererTeam, Ref: "rol_legal"}, names{}))
}

func TestChangeHelpers(t *testing.T) {
	t.Parallel()
	tEq(t, []Activity{Book}, ActivitiesOf("create", true))
	tEq(t, []Activity{Cancel, Delete}, ActivitiesOf("delete", true))
	tEq(t, []Activity{Share}, ActivitiesOf("change_access", false))
	tNil(t, ActivitiesOf("read", false))

	tEq(t, []string{"a@x.com", "b@y.com", "c@z.com", "+14155550100"}, AddressesIn([]any{
		"a@x.com, b@y.com", map[string]any{"email": "c@z.com"}, map[string]any{"phone": "+14155550100"},
	}))
	tEq(t, []string{"d@x.com"}, AddressesIn(map[string]any{"emailAddress": map[string]any{"address": "d@x.com"}}))

	got, ok := StartIn("2026-10-20T09:00:00-04:00", "")
	tOKNow(t, ok)
	tOK(t, got.Equal(time.Date(2026, 10, 20, 13, 0, 0, 0, time.UTC)))
	got, ok = StartIn("2026-10-20T09:00:00", "Europe/London")
	tOKNow(t, ok)
	tOK(t, got.Equal(time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)))
	_, ok = StartIn("2026-10-20T09:00:00", "")
	tOK(t, !(ok), "a start without an offset or zone is not a moment")
}

func TestCovers(t *testing.T) {
	t.Parallel()
	owner := &Answerer{Kind: AnswererJobOwner}
	anyCancel := Rule{Outcome: Ask, Activities: []Activity{Cancel}, Answerer: owner}
	cancelOutside := Rule{Outcome: Ask, Activities: []Activity{Cancel}, Answerer: owner, Conditions: Conditions{Reaching: &Reaching{Outside: true}}}
	contact := Rule{Outcome: Ask, Activities: []Activity{Contact}, Answerer: owner, Conditions: Conditions{Reaching: &Reaching{Outside: true}}}
	message := Rule{Outcome: Ask, Activities: []Activity{Message}, Answerer: owner, Conditions: Conditions{Reaching: &Reaching{Outside: true, FirstTime: true}}}
	toLegal := Rule{Outcome: Ask, Activities: []Activity{Cancel}, Answerer: &Answerer{Kind: AnswererTeam, Ref: "wrl_legal"}}
	marcus := Rule{Outcome: Ask, Activities: []Activity{Cancel}, Answerer: owner, Scope: Scope{People: []string{"usr_marcus"}}}

	cases := []struct {
		name string
		a, b Rule
		want bool
	}{
		{name: "any cancel covers cancelling outside", a: anyCancel, b: cancelOutside, want: true},
		{name: "cancelling outside does not cover any cancel", a: cancelOutside, b: anyCancel},
		{name: "contacting covers messaging, with a looser condition", a: contact, b: message, want: true},
		{name: "a different answerer is not redundant", a: anyCancel, b: toLegal},
		{name: "everyone covers one person's jobs", a: anyCancel, b: marcus, want: true},
		{name: "one person's jobs do not cover everyone's", a: marcus, b: anyCancel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tEq(t, tc.want, Covers(tc.a, tc.b))
		})
	}
}

func TestMayApply(t *testing.T) {
	t.Parallel()
	bookInterview := Shape{Apps: []string{"google_calendar", "zoom"}, EffectTypes: []string{"create", "send"}, ContactsPeople: true}
	starter := Starter("org_1", "live")
	tOK(t, starter[0].MayApply(bookInterview), "first contact may apply to an action that reaches people")
	tOK(t, !starter[3].MayApply(bookInterview), "paying does not apply to an action that moves no money")
	tOK(t, !starter[4].MayApply(bookInterview), "deleting does not apply to an action that deletes nothing")
	afterDue := Rule{Outcome: Ask, Activities: []Activity{Book}, Conditions: Conditions{AfterJobDue: true}}
	tOK(t, afterDue.MayApply(bookInterview), "a create may be a booking")
	tOK(t, !Rule{Outcome: Ask, Activities: []Activity{Book}, Apps: []string{"outlook"}}.MayApply(bookInterview), "a rule for another app")
}
