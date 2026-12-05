package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// countWindow is the period a rule's counts cover.
const countWindow = 30 * 24 * time.Hour

// recentDecisions is how many decisions a retrieved rule shows.
const recentDecisions = 10

var (
	appPattern    = regexp.MustCompile(`^[a-z][a-z0-9_]{1,62}$`)
	domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
)

// WorkspaceRules is the workspace's rules and company lists. The guard reads
// the rules on every change; this is where people read and change them.
type WorkspaceRules struct {
	store *storage.Store
	clock func() time.Time
	// apps names an app by id; nil leaves ids as they are.
	apps func(string) string
	// writer writes a rule from a sentence; nil when no model is configured.
	writer RuleWriter
}

// RuleWriter turns a sentence into rule fields.
type RuleWriter interface {
	Write(ctx context.Context, sentence string, ws rulewriter.Workspace) (rulewriter.Draft, error)
}

// WithWriter lets people type rules as sentences.
func (s *WorkspaceRules) WithWriter(w RuleWriter) *WorkspaceRules {
	s.writer = w
	return s
}

// ErrNoRuleWriter is returned when rules cannot be written from sentences on
// this deployment.
var ErrNoRuleWriter = errors.New("service: writing rules from a sentence is not set up on this deployment")

// NewWorkspaceRules builds the rules service. apps names an app by id, for
// sentences; nil shows the id.
func NewWorkspaceRules(store *storage.Store, now func() time.Time, apps func(string) string) *WorkspaceRules {
	if now == nil {
		now = time.Now
	}
	return &WorkspaceRules{store: store, clock: now, apps: apps}
}

// RuleRead is a rule as people read it.
type RuleRead struct {
	Rule         rules.Rule
	Sentence     string
	Parts        []rules.Part
	InsteadText  string
	ScopeText    string
	AnswererText string
	// Counts are the stops in the last 30 days, by outcome.
	Counts map[string]int
	// Recent is set on a single retrieve.
	Recent []storage.RuleDecision
	// Starter is set while the workspace has never edited its rules.
	Starter   bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// RuleFilter narrows a listing to the rules that apply to one job or may
// apply to one action. Empty fields filter nothing.
type RuleFilter struct {
	// MandateID keeps the rules whose scope covers the job.
	MandateID string
	// CapabilityID keeps the rules that may stop the action, from what its
	// current revision can do.
	CapabilityID string
}

// List returns the workspace's rules in order: its own, or the starter rules
// until it edits them.
func (s *WorkspaceRules) List(ctx context.Context, orgID, mode string, filter RuleFilter) ([]RuleRead, error) {
	set, err := s.current(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	if set, err = s.filter(ctx, orgID, mode, set, filter); err != nil {
		return nil, err
	}
	counts, err := s.store.RuleDecisionCounts(ctx, orgID, mode, s.clock().Add(-countWindow))
	if err != nil {
		return nil, err
	}
	n, err := s.namer(ctx, orgID, mode, set)
	if err != nil {
		return nil, err
	}
	out := make([]RuleRead, len(set))
	for i, r := range set {
		out[i] = s.read(r, n, counts)
	}
	return out, nil
}

// filter keeps the rules a job's scope or an action's shape admits.
func (s *WorkspaceRules) filter(ctx context.Context, orgID, mode string, set []storedRule, f RuleFilter) ([]storedRule, error) {
	if f.MandateID != "" {
		job, err := s.store.MandateRuleFacts(ctx, orgID, mode, f.MandateID)
		if err != nil {
			return nil, err
		}
		j := rules.Job{OwnerID: job.OwnerUserID, Teams: job.Teams}
		set = slices.DeleteFunc(set, func(r storedRule) bool { return !r.Rule.CoversJob(j) })
	}
	if f.CapabilityID != "" {
		c, err := s.store.GetCapability(ctx, f.CapabilityID, orgID, mode)
		if err != nil {
			return nil, err
		}
		rev, err := s.store.GetCapabilityRevision(ctx, f.CapabilityID, orgID, mode, c.CurrentRevision)
		if err != nil {
			return nil, err
		}
		var contract struct {
			Effects struct {
				Types          []string `json:"types"`
				MovesMoney     bool     `json:"moves_money"`
				ContactsPeople bool     `json:"contacts_people"`
			} `json:"effects"`
		}
		if len(rev.Contract) > 0 {
			if err := json.Unmarshal(rev.Contract, &contract); err != nil {
				return nil, fmt.Errorf("service: decode contract of %s: %w", f.CapabilityID, err)
			}
		}
		shape := rules.Shape{
			Apps: rev.Apps, EffectTypes: contract.Effects.Types,
			MovesMoney: contract.Effects.MovesMoney, ContactsPeople: contract.Effects.ContactsPeople,
		}
		set = slices.DeleteFunc(set, func(r storedRule) bool { return !r.Rule.MayApply(shape) })
	}
	return set, nil
}

// Get returns one rule with its recent decisions.
func (s *WorkspaceRules) Get(ctx context.Context, orgID, mode, id string) (RuleRead, error) {
	set, err := s.current(ctx, orgID, mode)
	if err != nil {
		return RuleRead{}, err
	}
	i := slices.IndexFunc(set, func(r storedRule) bool { return r.Rule.ID == id })
	if i < 0 {
		return RuleRead{}, storage.ErrNotFound
	}
	counts, err := s.store.RuleDecisionCounts(ctx, orgID, mode, s.clock().Add(-countWindow))
	if err != nil {
		return RuleRead{}, err
	}
	n, err := s.namer(ctx, orgID, mode, set[i:i+1])
	if err != nil {
		return RuleRead{}, err
	}
	out := s.read(set[i], n, counts)
	if out.Recent, err = s.store.RecentRuleDecisions(ctx, orgID, mode, id, recentDecisions); err != nil {
		return RuleRead{}, err
	}
	return out, nil
}

// Create adds a rule after the workspace's others.
func (s *WorkspaceRules) Create(ctx context.Context, orgID, mode, actorID string, r rules.Rule) (RuleRead, error) {
	r.ID = ids.New("rul")
	if err := s.check(ctx, orgID, mode, &r); err != nil {
		return RuleRead{}, err
	}
	if _, err := s.store.AddWorkspaceRule(ctx, orgID, mode, actorID, r, rules.Starter(orgID, mode)); err != nil {
		return RuleRead{}, err
	}
	return s.Get(ctx, orgID, mode, r.ID)
}

// Update replaces what a rule says, keeping its id and place.
func (s *WorkspaceRules) Update(ctx context.Context, orgID, mode, actorID, id string, r rules.Rule) (RuleRead, error) {
	r.ID = id
	if err := s.check(ctx, orgID, mode, &r); err != nil {
		return RuleRead{}, err
	}
	if _, err := s.store.UpdateWorkspaceRule(ctx, orgID, mode, actorID, r, rules.Starter(orgID, mode)); err != nil {
		return RuleRead{}, err
	}
	return s.Get(ctx, orgID, mode, id)
}

// Delete removes a rule.
func (s *WorkspaceRules) Delete(ctx context.Context, orgID, mode, actorID, id string) error {
	return s.store.DeleteWorkspaceRule(ctx, orgID, mode, actorID, id, rules.Starter(orgID, mode))
}

// RulesForNeeds maps each need a workspace rule raised to the rule's id, so
// Needs you can offer to change the rule that asked.
func (s *WorkspaceRules) RulesForNeeds(ctx context.Context, orgID string, needIDs []string) (map[string]string, error) {
	return s.store.RulesForNeeds(ctx, orgID, needIDs)
}

// storedRule is a rule with when it was saved, if it was.
type storedRule struct {
	Rule      rules.Rule
	Starter   bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

func (s *WorkspaceRules) current(ctx context.Context, orgID, mode string) ([]storedRule, error) {
	saved, customized, err := s.store.WorkspaceRules(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	if !customized {
		starter := rules.Starter(orgID, mode)
		out := make([]storedRule, len(starter))
		for i, r := range starter {
			out[i] = storedRule{Rule: r, Starter: true}
		}
		return out, nil
	}
	out := make([]storedRule, len(saved))
	for i, w := range saved {
		created, updated := w.CreatedAt, w.UpdatedAt
		out[i] = storedRule{Rule: w.Rule, CreatedAt: &created, UpdatedAt: &updated}
	}
	return out, nil
}

func (s *WorkspaceRules) read(r storedRule, n rules.Namer, counts map[string]map[string]int) RuleRead {
	out := RuleRead{
		Rule: r.Rule, Sentence: rules.Sentence(r.Rule, n), Parts: rules.SentenceParts(r.Rule, n), InsteadText: rules.InsteadText(r.Rule),
		ScopeText: rules.ScopeText(r.Rule.Scope, n), Starter: r.Starter, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		Counts: map[string]int{storage.RuleAsked: 0, storage.RuleHeld: 0, storage.RuleRefused: 0},
	}
	for outcome, c := range counts[r.Rule.ID] {
		out.Counts[outcome] = c
	}
	if r.Rule.Answerer != nil {
		out.AnswererText = rules.AnswererText(*r.Rule.Answerer, n)
	}
	return out
}

// check normalizes a rule and refuses one the guard could not enforce as
// written, or that names a team or list the workspace does not have.
func (s *WorkspaceRules) check(ctx context.Context, orgID, mode string, r *rules.Rule) error {
	for i, a := range r.Apps {
		if !appPattern.MatchString(a) {
			return invalidRule("apps", fmt.Sprintf("%q is not an app id", a))
		}
		r.Apps[i] = a
	}
	for i, e := range r.Conditions.OnCalendarsOf {
		e = strings.ToLower(strings.TrimSpace(e))
		if !strings.Contains(e, "@") {
			return invalidRule("conditions.on_calendars_of", fmt.Sprintf("%q is not an email address", e))
		}
		r.Conditions.OnCalendarsOf[i] = e
	}
	if err := r.Validate(); err != nil {
		return invalidRule("rule", err.Error())
	}
	var teams []string
	teams = append(teams, r.Scope.Teams...)
	for _, a := range []*rules.Answerer{r.Answerer, r.Backup} {
		if a != nil && a.Kind == rules.AnswererTeam {
			teams = append(teams, a.Ref)
		}
	}
	for _, t := range teams {
		if _, err := s.store.GetWorkspaceRole(ctx, t, orgID, mode); errors.Is(err, storage.ErrNotFound) {
			return invalidRule("team", fmt.Sprintf("no team %q", t))
		} else if err != nil {
			return err
		}
	}
	if rc := r.Conditions.Reaching; rc != nil {
		for _, l := range rc.Lists {
			if _, err := s.store.GetCompanyList(ctx, l, orgID, mode); errors.Is(err, storage.ErrNotFound) {
				return invalidRule("conditions.reaching.lists", fmt.Sprintf("no company list %q", l))
			} else if err != nil {
				return err
			}
		}
	}
	return nil
}

func invalidRule(param, msg string) error {
	return &ontology.Error{Code: ontology.CodeInvalidParameter, Param: param, Msg: msg}
}

// namer reads the names a set of rules mentions.
func (s *WorkspaceRules) namer(ctx context.Context, orgID, mode string, set []storedRule) (rules.Namer, error) {
	n := ruleNames{people: map[string]string{}, emails: map[string]string{}, teams: map[string]string{}, lists: map[string]string{}, apps: s.apps}
	org, err := s.store.GetOrganization(ctx, orgID)
	if err != nil {
		return nil, err
	}
	n.workspace = org.Name
	var people, emails []string
	for _, r := range set {
		people = append(people, r.Rule.Scope.People...)
		for _, a := range []*rules.Answerer{r.Rule.Answerer, r.Rule.Backup} {
			if a != nil && a.Kind == rules.AnswererPerson {
				people = append(people, a.Ref)
			}
		}
		emails = append(emails, r.Rule.Conditions.OnCalendarsOf...)
	}
	if n.people, err = s.store.PersonNames(ctx, orgID, people); err != nil {
		return nil, err
	}
	if n.emails, err = s.store.ContactNames(ctx, orgID, mode, emails); err != nil {
		return nil, err
	}
	roles, err := s.store.ListWorkspaceRoles(ctx, orgID, mode, 500, nil, nil)
	if err != nil {
		return nil, err
	}
	for _, r := range roles {
		n.teams[r.ID] = r.Name
	}
	lists, err := s.store.CompanyLists(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	for _, l := range lists {
		n.lists[l.ID] = "the " + l.Name + " list"
	}
	return n, nil
}

// ruleNames is a rules.Namer over names read for one listing.
type ruleNames struct {
	workspace                    string
	people, emails, teams, lists map[string]string
	apps                         func(string) string
}

func (n ruleNames) Workspace() string { return n.workspace }

func (n ruleNames) Person(id string) string { return orID(n.people[id], id) }

func (n ruleNames) Email(address string) string { return orID(n.emails[address], address) }

func (n ruleNames) Team(id string) string { return orID(n.teams[id], id) }

func (n ruleNames) List(id string) string { return orID(n.lists[id], id) }

func (n ruleNames) App(app string) string {
	if n.apps == nil {
		return app
	}
	return orID(n.apps(app), app)
}

func orID(name, id string) string {
	if name == "" {
		return id
	}
	return name
}

// CompanyLists returns the workspace's company lists.
func (s *WorkspaceRules) CompanyLists(ctx context.Context, orgID, mode string) ([]storage.CompanyList, error) {
	return s.store.CompanyLists(ctx, orgID, mode)
}

// CompanyList returns one company list.
func (s *WorkspaceRules) CompanyList(ctx context.Context, orgID, mode, id string) (storage.CompanyList, error) {
	return s.store.GetCompanyList(ctx, id, orgID, mode)
}

// CreateCompanyList adds a company list.
func (s *WorkspaceRules) CreateCompanyList(ctx context.Context, orgID, mode, actorID, name string, domains []string) (storage.CompanyList, error) {
	name, domains, err := checkList(name, domains)
	if err != nil {
		return storage.CompanyList{}, err
	}
	return s.store.AddCompanyList(ctx, orgID, mode, actorID, name, domains)
}

// UpdateCompanyList replaces a list's name and domains.
func (s *WorkspaceRules) UpdateCompanyList(ctx context.Context, orgID, mode, id, name string, domains []string) (storage.CompanyList, error) {
	name, domains, err := checkList(name, domains)
	if err != nil {
		return storage.CompanyList{}, err
	}
	return s.store.UpdateCompanyList(ctx, id, orgID, mode, name, domains)
}

// DeleteCompanyList removes a company list.
func (s *WorkspaceRules) DeleteCompanyList(ctx context.Context, orgID, mode, id string) error {
	return s.store.DeleteCompanyList(ctx, id, orgID, mode)
}

// checkList normalizes a list's domains: lower case, no "www.", no
// duplicates, and each one a domain.
func checkList(name string, domains []string) (string, []string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 100 {
		return "", nil, invalidRule("name", "a list needs a name of at most 100 characters")
	}
	out := make([]string, 0, len(domains))
	for _, d := range domains {
		d = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "www.")
		if _, after, ok := strings.Cut(d, "@"); ok {
			d = after
		}
		if !domainPattern.MatchString(d) {
			return "", nil, invalidRule("domains", fmt.Sprintf("%q is not an email domain", d))
		}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return name, out, nil
}

// replayLimit bounds how many recent changes a preview replays.
const replayLimit = 5000

// RulePreview is a rule someone is writing, before it is saved.
type RulePreview struct {
	// Read is the rule as it would read. Its Counts are what it would have
	// done over the last 30 days.
	Read RuleRead
	// Covers are the saved rules this one makes redundant.
	Covers []string
	// CoveredBy is a saved rule that already does what this one does, if any.
	CoveredBy string
}

// Preview shows a rule before it is saved: how it reads, what it would have
// done to the last 30 days of work, and which saved rules it overlaps.
func (s *WorkspaceRules) Preview(ctx context.Context, orgID, mode string, r rules.Rule) (RulePreview, error) {
	r.ID = "rul_preview"
	if err := s.check(ctx, orgID, mode, &r); err != nil {
		return RulePreview{}, err
	}
	set, err := s.current(ctx, orgID, mode)
	if err != nil {
		return RulePreview{}, err
	}
	// A paused rule's preview still says what it would do when on.
	on := r
	on.Off = false
	would, err := s.replay(ctx, orgID, mode, on)
	if err != nil {
		return RulePreview{}, err
	}
	n, err := s.namer(ctx, orgID, mode, append(set, storedRule{Rule: r}))
	if err != nil {
		return RulePreview{}, err
	}
	out := RulePreview{Read: s.read(storedRule{Rule: r}, n, map[string]map[string]int{r.ID: would})}
	for _, saved := range set {
		switch {
		case rules.Covers(r, saved.Rule):
			out.Covers = append(out.Covers, saved.Rule.ID)
		case out.CoveredBy == "" && !saved.Rule.Off && rules.Covers(saved.Rule, r):
			out.CoveredBy = saved.Rule.ID
		}
	}
	return out, nil
}

// replay counts what a rule would have done to recently checked changes.
func (s *WorkspaceRules) replay(ctx context.Context, orgID, mode string, r rules.Rule) (map[string]int, error) {
	docs, err := s.store.RecentRuleChecks(ctx, orgID, mode, s.clock().Add(-countWindow), replayLimit)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, doc := range docs {
		var f rules.Facts
		if json.Unmarshal(doc, &f) != nil {
			continue
		}
		ruling := rules.Decide([]rules.Rule{r}, f)
		switch {
		case ruling.Runs():
		case ruling.Waits():
			out[storage.RuleHeld]++
		case ruling.Outcome == rules.Never:
			out[storage.RuleRefused]++
		default:
			out[storage.RuleAsked]++
		}
	}
	return out, nil
}

// Write turns a sentence into a rule and previews it. you is the user id of
// the person typing it, empty for an API key. Note is what the writer
// assumed. A sentence the rules cannot express returns a
// *rulewriter.CannotError.
func (s *WorkspaceRules) Write(ctx context.Context, orgID, mode, you, sentence string) (RulePreview, string, error) {
	if s.writer == nil {
		return RulePreview{}, "", ErrNoRuleWriter
	}
	ws, err := s.workspace(ctx, orgID, mode)
	if err != nil {
		return RulePreview{}, "", err
	}
	ws.You = you
	// The writer's model call is the workspace's; the admission decorator
	// refuses one that names no workspace.
	d, err := s.writer.Write(admission.WithIdentity(ctx, admission.Identity{OrgID: orgID, Mode: mode}), sentence, ws)
	if err != nil {
		return RulePreview{}, "", err
	}
	p, err := s.Preview(ctx, orgID, mode, d.Rule)
	return p, d.Note, err
}

// workspace is what the writer may refer to: the workspace's people, teams,
// company lists and connected apps.
func (s *WorkspaceRules) workspace(ctx context.Context, orgID, mode string) (rulewriter.Workspace, error) {
	org, err := s.store.GetOrganization(ctx, orgID)
	if err != nil {
		return rulewriter.Workspace{}, err
	}
	ws := rulewriter.Workspace{Name: org.Name, Currency: "usd"}
	if l, err := s.store.WorkspaceLimits(ctx, orgID); err == nil && l.Currency != "" {
		ws.Currency = l.Currency
	} else if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return rulewriter.Workspace{}, err
	}
	people, err := s.store.WorkspacePeople(ctx, orgID)
	if err != nil {
		return rulewriter.Workspace{}, err
	}
	for _, p := range people {
		ws.People = append(ws.People, rulewriter.Named{ID: p.UserID, Name: p.Name})
	}
	roles, err := s.store.ListWorkspaceRoles(ctx, orgID, mode, 500, nil, nil)
	if err != nil {
		return rulewriter.Workspace{}, err
	}
	for _, r := range roles {
		ws.Teams = append(ws.Teams, rulewriter.Named{ID: r.ID, Name: r.Name})
	}
	lists, err := s.store.CompanyLists(ctx, orgID, mode)
	if err != nil {
		return rulewriter.Workspace{}, err
	}
	for _, l := range lists {
		ws.Lists = append(ws.Lists, rulewriter.Named{ID: l.ID, Name: l.Name})
	}
	accounts, err := s.store.ConnectedAccounts(ctx, orgID, mode)
	if err != nil {
		return rulewriter.Workspace{}, err
	}
	seen := map[string]bool{}
	for _, own := range []string{"email", "sms", "phone", "browser"} {
		accounts = append(accounts, storage.ConnectedAccount{Connector: own})
	}
	for _, a := range accounts {
		if seen[a.Connector] {
			continue
		}
		seen[a.Connector] = true
		name := a.Connector
		if s.apps != nil {
			name = orID(s.apps(a.Connector), a.Connector)
		}
		ws.Apps = append(ws.Apps, rulewriter.Named{ID: a.Connector, Name: name})
	}
	return ws, nil
}
