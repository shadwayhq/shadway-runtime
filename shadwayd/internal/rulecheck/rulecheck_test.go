package rulecheck

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeStore struct {
	saved      []storage.WorkspaceRule
	customized bool
	job        storage.JobRuleFacts
	accounts   []storage.ConnectedAccount
	known      []string
	lists      map[string][]string
}

func (f *fakeStore) WorkspaceRules(context.Context, string, string) ([]storage.WorkspaceRule, bool, error) {
	return f.saved, f.customized, nil
}

func (f *fakeStore) JobRuleFacts(context.Context, string) (storage.JobRuleFacts, error) {
	return f.job, nil
}

func (f *fakeStore) ConnectedAccounts(context.Context, string, string) ([]storage.ConnectedAccount, error) {
	return f.accounts, nil
}

func (f *fakeStore) ClaimedEmailDomains(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (f *fakeStore) KnownContacts(_ context.Context, _, _ string, values []string) ([]string, error) {
	var out []string
	for _, v := range values {
		for _, k := range f.known {
			if v == k {
				out = append(out, v)
			}
		}
	}
	return out, nil
}

func (f *fakeStore) CompanyListsFor(_ context.Context, _, _ string, domains []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, d := range domains {
		if l, ok := f.lists[d]; ok {
			out[d] = l
		}
	}
	return out, nil
}

func (f *fakeStore) RememberContacts(_ context.Context, _, _ string, values []string) error {
	f.known = append(f.known, values...)
	return nil
}

func (f *fakeStore) RecordRuleCheck(context.Context, string, string, string, []byte, time.Time) error {
	return nil
}

func (f *fakeStore) WorkspaceLimits(context.Context, string) (storage.WorkspaceLimits, error) {
	return storage.WorkspaceLimits{Currency: "gbp"}, nil
}

var at = time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)

func newChecker(t *testing.T, s *fakeStore) *Checker {
	t.Helper()
	return New(s)
}

func TestStarterRulesAskBeforeFirstContactOutside(t *testing.T) {
	t.Parallel()
	s := &fakeStore{
		job:      storage.JobRuleFacts{OwnerUserID: "usr_alex"},
		accounts: []storage.ConnectedAccount{{Connector: "gmail", Account: "talent@acme.com"}},
		known:    []string{"omar@example.com"},
	}
	c := newChecker(t, s)
	send := func(to ...string) Result {
		res, err := c.Check(context.Background(), Request{
			OrgID: "org_1", Mode: "live", TaskID: "tsk_1", At: at,
			Effect: rules.Effect{App: "gmail", Activities: []rules.Activity{rules.Message}, Addresses: to},
		})
		tNoErr(t, err)
		return res
	}

	res := send("Priya Raman <Priya@Lumen.com>")
	tEq(t, rules.Ask, res.Ruling.Outcome)
	tEq(t, []string{"priya@lumen.com"}, res.FirstContacts)
	tEq(t, "usr_alex", res.OwnerUserID)

	tOK(t, send("omar@example.com").Ruling.Runs(), "a known contact")
	tOK(t, send("maya@acme.com").Ruling.Runs(), "someone at the workspace's own domain")
}

func TestCalendarAndTimeFacts(t *testing.T) {
	t.Parallel()
	due := at.Add(48 * time.Hour)
	maya := rules.Rule{
		ID: "rul_maya", Outcome: rules.Ask, Activities: []rules.Activity{rules.Book},
		Conditions: rules.Conditions{OnCalendarsOf: []string{"maya@acme.com"}}, Answerer: &rules.Answerer{Kind: rules.AnswererPerson, Ref: "usr_maya"},
	}
	afterDue := rules.Rule{
		ID: "rul_due", Outcome: rules.Ask, Activities: []rules.Activity{rules.Book},
		Conditions: rules.Conditions{AfterJobDue: true}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
	}
	s := &fakeStore{
		customized: true, saved: []storage.WorkspaceRule{{Rule: maya}, {Rule: afterDue}},
		job:      storage.JobRuleFacts{OwnerUserID: "usr_alex", Due: &due},
		accounts: []storage.ConnectedAccount{{Connector: "google_calendar", Account: "maya@acme.com"}},
	}
	c := newChecker(t, s)
	check := func(e rules.Effect) Result {
		res, err := c.Check(context.Background(), Request{OrgID: "org_1", Mode: "live", TaskID: "tsk_1", At: at, Effect: e})
		tNoErr(t, err)
		return res
	}
	early := at.Add(24 * time.Hour)
	late := at.Add(72 * time.Hour)

	res := check(rules.Effect{App: "google_calendar", Activities: []rules.Activity{rules.Book}, Calendars: []string{"primary"}, Start: &early})
	tEq(t, "rul_maya", res.Ruling.Rule.ID, "primary is the connected account's calendar")
	tEq(t, []string{"maya@acme.com"}, res.Facts.Calendars)

	res = check(rules.Effect{App: "google_calendar", Activities: []rules.Activity{rules.Book}, Calendars: []string{"sam@acme.com"}, Start: &late})
	tEq(t, "rul_due", res.Ruling.Rule.ID)

	res = check(rules.Effect{App: "google_calendar", Activities: []rules.Activity{rules.Book}, Calendars: []string{"sam@acme.com"}, Start: &early})
	tOK(t, res.Ruling.Runs())
}

func TestPhoneZonesAndAmounts(t *testing.T) {
	t.Parallel()
	c := newChecker(t, &fakeStore{known: []string{"+12125550100"}})

	// 9:00 UTC is 5:00 in New York: the starter rule holds the call until
	// 8:00 there.
	res, err := c.Check(context.Background(), Request{
		OrgID: "org_1", Mode: "live", At: at,
		Effect: rules.Effect{App: "phone", Activities: []rules.Activity{rules.Call}, Addresses: []string{"+1 212 555 0100"}},
	})
	tNoErr(t, err)
	tLen(t, res.Facts.People, 1)
	tEq(t, []string{"America/New_York"}, res.Facts.People[0].Zones)
	tOK(t, res.Ruling.Waits())
	tOK(t, res.Ruling.Until.Equal(time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)))

	res, err = c.Check(context.Background(), Request{
		OrgID: "org_1", Mode: "live", At: at, AmountMinor: 480_000,
		Effect: rules.Effect{App: "xero", Activities: []rules.Activity{rules.Create}},
	})
	tNoErr(t, err)
	tEq(t, &rules.Money{Minor: 480_000, Currency: "gbp"}, res.Facts.Amount)
	tEq(t, rules.Ask, res.Ruling.Outcome, "a change that moves money is a payment")
}

func TestCompanyLists(t *testing.T) {
	t.Parallel()
	competitors := rules.Rule{
		ID: "rul_comp", Outcome: rules.Never, Activities: []rules.Activity{rules.Message}, Instead: rules.InsteadSkip,
		Conditions: rules.Conditions{Reaching: &rules.Reaching{Lists: []string{"lst_c"}}},
	}
	c := newChecker(t, &fakeStore{customized: true, saved: []storage.WorkspaceRule{{Rule: competitors}}, lists: map[string][]string{"rival.com": {"lst_c"}}})
	res, err := c.Check(context.Background(), Request{
		OrgID: "org_1", Mode: "live", At: at,
		Effect: rules.Effect{App: "gmail", Activities: []rules.Activity{rules.Message}, Addresses: []string{"a@partner.com", "b@rival.com"}},
	})
	tNoErr(t, err)
	tEq(t, rules.Never, res.Ruling.Outcome)
}

func TestRoute(t *testing.T) {
	t.Parallel()
	legal := rules.Rule{
		ID: "rul_legal", Outcome: rules.Ask, Activities: []rules.Activity{rules.Agree},
		Answerer: &rules.Answerer{Kind: rules.AnswererTeam, Ref: "rol_legal"},
		Backup:   &rules.Answerer{Kind: rules.AnswererPerson, Ref: "usr_sam"},
	}
	due := at.Add(4 * time.Hour)
	route, ok := Route(legal, "usr_alex", &due, at)
	tOKNow(t, ok)
	tNoErr(t, (shadway.ApprovalRouting{Routes: []shadway.ApprovalRoute{route}}).Validate())
	tEq(t, shadway.Assignee{Kind: shadway.AssigneeRole, Ref: "rol_legal"}, route.Assignee)
	tEq(t, 2*time.Hour, route.NotifyAfter, "the backup is asked halfway to when it's needed")
	tEq(t, 4*time.Hour, route.Timeout)
	tEq(t, shadway.OnTimeoutSkip, route.OnTimeout)

	route, ok = Route(legal, "usr_alex", nil, at)
	tOKNow(t, ok)
	tEq(t, 4*time.Hour, route.NotifyAfter)
	tZero(t, route.Timeout, "with no due date the question waits")

	owner := rules.Rule{ID: "rul_o", Outcome: rules.Ask, Activities: []rules.Activity{rules.Pay}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner}}
	route, ok = Route(owner, "usr_alex", nil, at)
	tOKNow(t, ok)
	tEq(t, shadway.Assignee{Kind: shadway.AssigneePerson, Ref: "usr_alex"}, route.Assignee)
	_, ok = Route(owner, "", nil, at)
	tOK(t, !(ok), "a job started with an API key has no owner to ask")
}
