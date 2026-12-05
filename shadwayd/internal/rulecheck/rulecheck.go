// Package rulecheck applies a workspace's rules to one change. A driver
// describes the change as it knows it (the app, the kinds of change, the
// addresses it reaches, the event it books); the checker adds what the
// workspace knows (the job, who is outside it, who Shadway has contacted,
// time zones, company lists) and decides.
//
// Rules are read for every change, so a rule a person adds applies to jobs
// already running.
package rulecheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/nyaruka/phonenumbers/v2"
	"github.com/nyaruka/phonenumbers/v2/timezone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Store is what the checker reads.
type Store interface {
	WorkspaceRules(ctx context.Context, orgID, mode string) ([]storage.WorkspaceRule, bool, error)
	JobRuleFacts(ctx context.Context, taskID string) (storage.JobRuleFacts, error)
	ConnectedAccounts(ctx context.Context, orgID, mode string) ([]storage.ConnectedAccount, error)
	ClaimedEmailDomains(ctx context.Context, orgID, mode string) ([]string, error)
	KnownContacts(ctx context.Context, orgID, mode string, values []string) ([]string, error)
	CompanyListsFor(ctx context.Context, orgID, mode string, domains []string) (map[string][]string, error)
	WorkspaceLimits(ctx context.Context, orgID string) (storage.WorkspaceLimits, error)
	RememberContacts(ctx context.Context, orgID, mode string, values []string) error
	RecordRuleCheck(ctx context.Context, orgID, mode, taskID string, facts []byte, at time.Time) error
}

// Checker applies a workspace's rules to changes.
type Checker struct {
	store Store
}

// New builds a checker over store.
func New(store Store) *Checker {
	return &Checker{store: store}
}

// Request is one change to check.
type Request struct {
	OrgID string
	Mode  string
	// TaskID is the job's task; empty for a change no job makes.
	TaskID      string
	Effect      rules.Effect
	AmountMinor int64
	At          time.Time
}

// Result is the rules' decision on a change and the facts it was made on.
type Result struct {
	Ruling rules.Ruling
	Facts  rules.Facts
	// FirstContacts are the reached addresses Shadway has not been in touch
	// with before, canonical.
	FirstContacts []string
	// OwnerUserID is the user id of the person who started the job, who
	// answers a rule that asks the job owner.
	OwnerUserID string
}

// consumerDomains are email providers anyone can sign up to. A workspace
// whose connected account is at one of them does not own the domain, so
// only that address counts as inside it.
var consumerDomains = []string{
	"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com",
	"yahoo.com", "icloud.com", "me.com", "aol.com", "proton.me", "protonmail.com",
}

// Check decides the workspace's rules for a change.
func (c *Checker) Check(ctx context.Context, req Request) (Result, error) {
	set, err := c.rules(ctx, req.OrgID, req.Mode)
	if err != nil {
		return Result{}, err
	}
	var out Result
	f := rules.Facts{
		App: req.Effect.App, Activities: slices.Clone(req.Effect.Activities), Start: req.Effect.Start,
		PeopleUnknown: req.Effect.AudienceUnknown, At: req.At,
	}
	if req.TaskID != "" {
		job, err := c.store.JobRuleFacts(ctx, req.TaskID)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return Result{}, err
		}
		f.Job = rules.Job{OwnerID: job.OwnerUserID, Teams: job.Teams, Due: job.Due}
		out.OwnerUserID = job.OwnerUserID
	}
	if req.AmountMinor > 0 {
		currency, err := c.currency(ctx, req.OrgID)
		if err != nil {
			return Result{}, err
		}
		f.Amount = &rules.Money{Minor: req.AmountMinor, Currency: currency}
		if !slices.Contains(f.Activities, rules.Pay) {
			f.Activities = append(f.Activities, rules.Pay)
		}
	}
	accounts, err := c.store.ConnectedAccounts(ctx, req.OrgID, req.Mode)
	if err != nil {
		return Result{}, err
	}
	f.Calendars, f.CalendarUnknown = calendars(req.Effect, accounts)
	if len(req.Effect.Addresses) > 0 {
		people, first, err := c.people(ctx, req, accounts)
		if err != nil {
			return Result{}, err
		}
		f.People, out.FirstContacts = people, first
	}
	out.Facts = f
	out.Ruling = rules.Decide(set, f)
	// Keep the facts so a rule someone is writing can be replayed over recent
	// work.
	doc, err := json.Marshal(f)
	if err != nil {
		return Result{}, fmt.Errorf("rulecheck: encode facts: %w", err)
	}
	if err := c.store.RecordRuleCheck(ctx, req.OrgID, req.Mode, req.TaskID, doc, req.At); err != nil {
		return Result{}, err
	}
	return out, nil
}

// rules are the workspace's saved rules, or the starter rules until it
// edits them.
func (c *Checker) rules(ctx context.Context, orgID, mode string) ([]rules.Rule, error) {
	saved, customized, err := c.store.WorkspaceRules(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	if !customized {
		return rules.Starter(orgID, mode), nil
	}
	out := make([]rules.Rule, len(saved))
	for i, r := range saved {
		out[i] = r.Rule
	}
	return out, nil
}

func (c *Checker) currency(ctx context.Context, orgID string) (string, error) {
	l, err := c.store.WorkspaceLimits(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && l.Currency == "") {
		return "usd", nil
	}
	if err != nil {
		return "", fmt.Errorf("rulecheck: read currency: %w", err)
	}
	return l.Currency, nil
}

// calendars resolves the calendars a change writes to into the emails of
// the people they belong to. A calendar named by the app's default
// ("primary", or none) is the connected account's own, when the workspace
// has exactly one connection to the app; otherwise whose it is is unknown.
func calendars(e rules.Effect, accounts []storage.ConnectedAccount) ([]string, bool) {
	var out []string
	unknown := false
	for _, raw := range e.Calendars {
		raw = strings.ToLower(strings.TrimSpace(raw))
		if strings.Contains(raw, "@") {
			out = append(out, raw)
			continue
		}
		if raw != "" && raw != "primary" {
			unknown = true
			continue
		}
		var own []string
		for _, a := range accounts {
			if a.Connector == e.App {
				own = append(own, strings.ToLower(a.Account))
			}
		}
		if len(own) != 1 {
			unknown = true
			continue
		}
		out = append(out, own[0])
	}
	return out, unknown
}

// people establishes what the workspace knows about each reached address.
func (c *Checker) people(ctx context.Context, req Request, accounts []storage.ConnectedAccount) ([]rules.Person, []string, error) {
	inside, insideAddrs, err := c.inside(ctx, req.OrgID, req.Mode, accounts)
	if err != nil {
		return nil, nil, err
	}
	var addrs, domains []string
	for _, raw := range req.Effect.Addresses {
		a := Canonical(raw)
		if a == "" || slices.Contains(addrs, a) {
			continue
		}
		addrs = append(addrs, a)
		if d := domainOf(a); d != "" && !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	known, err := c.store.KnownContacts(ctx, req.OrgID, req.Mode, addrs)
	if err != nil {
		return nil, nil, err
	}
	lists, err := c.store.CompanyListsFor(ctx, req.OrgID, req.Mode, domains)
	if err != nil {
		return nil, nil, err
	}
	people := make([]rules.Person, 0, len(addrs))
	var first []string
	for _, a := range addrs {
		p := rules.Person{Address: a, FirstTime: rules.No, Outside: rules.Unknown}
		if !slices.Contains(known, a) {
			p.FirstTime = rules.Yes
			first = append(first, a)
		}
		if d := domainOf(a); d != "" {
			p.Lists = lists[d]
			switch {
			case slices.Contains(insideAddrs, a) || slices.Contains(inside, d):
				p.Outside = rules.No
			case len(inside) > 0 || slices.Contains(consumerDomains, d):
				p.Outside = rules.Yes
			}
		} else {
			p.Zones = phoneZones(a)
		}
		people = append(people, p)
	}
	return people, first, nil
}

// inside returns the email domains the workspace owns and the addresses it
// acts as: its claimed sending domains, and the domains of its connected
// accounts other than consumer providers.
func (c *Checker) inside(ctx context.Context, orgID, mode string, accounts []storage.ConnectedAccount) ([]string, []string, error) {
	domains, err := c.store.ClaimedEmailDomains(ctx, orgID, mode)
	if err != nil {
		return nil, nil, err
	}
	var addrs []string
	for _, a := range accounts {
		addr := Canonical(a.Account)
		d := domainOf(addr)
		if d == "" {
			continue
		}
		addrs = append(addrs, addr)
		if !slices.Contains(consumerDomains, d) && !slices.Contains(domains, d) {
			domains = append(domains, d)
		}
	}
	return domains, addrs, nil
}

// Canonical is an address as contacts store it: a lower-case email, or an
// E.164 phone number. It returns "" for something that is neither.
func Canonical(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "@") {
		if a, err := mail.ParseAddress(raw); err == nil {
			raw = a.Address
		}
		return strings.ToLower(raw)
	}
	if phone, err := recipients.CanonicalDestination("phone", raw); err == nil {
		return phone
	}
	return ""
}

func domainOf(addr string) string {
	_, d, ok := strings.Cut(addr, "@")
	if !ok {
		return ""
	}
	return d
}

// phoneZones are the time zones a phone number may ring in. A number the
// library cannot place gives none, which rules read as unknown.
func phoneZones(e164 string) []string {
	num, err := phonenumbers.Parse(e164, "")
	if err != nil {
		return nil
	}
	zones, err := timezone.GetTimeZonesForNumber(num)
	if err != nil {
		return nil
	}
	var out []string
	for _, z := range zones {
		if _, err := time.LoadLocation(z); err == nil {
			out = append(out, z)
		}
	}
	return out
}
