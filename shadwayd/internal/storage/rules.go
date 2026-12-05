package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Rule decision outcomes and resolutions, as rule_decisions stores them.
const (
	RuleAsked   = "asked"
	RuleHeld    = "held"
	RuleRefused = "refused"

	RuleApproved = "approved"
	RuleDeclined = "declined"
	RuleExpired  = "expired"
)

// WorkspaceRule is one of a workspace's saved rules.
type WorkspaceRule struct {
	Rule      rules.Rule
	Position  int32
	CreatedBy string
	CreatedAt time.Time
	UpdatedBy string
	UpdatedAt time.Time
}

// WorkspaceRules returns a workspace's saved rules in order, and whether it
// has ever edited them. A workspace that has not uses the starter rules,
// which the caller supplies.
func (s *Store) WorkspaceRules(ctx context.Context, orgID, mode string) ([]WorkspaceRule, bool, error) {
	customized, err := s.q.RulesCustomized(ctx, sqlcgen.RulesCustomizedParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, false, fmt.Errorf("storage: read rule settings: %w", err)
	}
	rows, err := s.q.ListWorkspaceRules(ctx, sqlcgen.ListWorkspaceRulesParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, false, fmt.Errorf("storage: list rules: %w", err)
	}
	out := make([]WorkspaceRule, 0, len(rows))
	for _, row := range rows {
		r, err := ruleFromRow(row)
		if err != nil {
			return nil, false, err
		}
		out = append(out, r)
	}
	return out, customized, nil
}

// AddWorkspaceRule saves a new rule after the workspace's others. The first
// edit a workspace makes first writes the starter rules it was using (seed),
// so the edit applies to what it actually had.
func (s *Store) AddWorkspaceRule(ctx context.Context, orgID, mode, by string, r rules.Rule, seed []rules.Rule) (WorkspaceRule, error) {
	var out WorkspaceRule
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := customizeRules(ctx, q, orgID, mode, by, seed); err != nil {
			return err
		}
		pos, err := q.NextRulePosition(ctx, sqlcgen.NextRulePositionParams{OrgID: orgID, Mode: mode})
		if err != nil {
			return fmt.Errorf("storage: next rule position: %w", err)
		}
		out, err = insertRule(ctx, q, orgID, mode, by, pos, r)
		return err
	})
	return out, err
}

// UpdateWorkspaceRule replaces a rule's fields, keeping its place. It returns
// ErrNotFound when the workspace has no such rule.
func (s *Store) UpdateWorkspaceRule(ctx context.Context, orgID, mode, by string, r rules.Rule, seed []rules.Rule) (WorkspaceRule, error) {
	var out WorkspaceRule
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := customizeRules(ctx, q, orgID, mode, by, seed); err != nil {
			return err
		}
		doc, err := json.Marshal(r)
		if err != nil {
			return fmt.Errorf("storage: encode rule: %w", err)
		}
		row, err := q.UpdateWorkspaceRule(ctx, sqlcgen.UpdateWorkspaceRuleParams{Rule: doc, UpdatedBy: by, ID: r.ID, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: update rule %s: %w", r.ID, err)
		}
		out, err = ruleFromRow(row)
		return err
	})
	return out, err
}

// DeleteWorkspaceRule removes a rule. It returns ErrNotFound when the
// workspace has no such rule.
func (s *Store) DeleteWorkspaceRule(ctx context.Context, orgID, mode, by, id string, seed []rules.Rule) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := customizeRules(ctx, q, orgID, mode, by, seed); err != nil {
			return err
		}
		n, err := q.DeleteWorkspaceRule(ctx, sqlcgen.DeleteWorkspaceRuleParams{ID: id, OrgID: orgID, Mode: mode})
		if err != nil {
			return fmt.Errorf("storage: delete rule %s: %w", id, err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// customizeRules takes the workspace's rule lock and, on its first edit,
// writes the starter rules it was using.
func customizeRules(ctx context.Context, q *sqlcgen.Queries, orgID, mode, by string, seed []rules.Rule) error {
	if err := q.LockRuleSettings(ctx, sqlcgen.LockRuleSettingsParams{OrgID: orgID, Mode: mode}); err != nil {
		return fmt.Errorf("storage: lock rules: %w", err)
	}
	customized, err := q.RulesCustomized(ctx, sqlcgen.RulesCustomizedParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return fmt.Errorf("storage: read rule settings: %w", err)
	}
	if !customized {
		for i, r := range seed {
			if _, err := insertRule(ctx, q, orgID, mode, by, int32(i), r); err != nil {
				return err
			}
		}
	}
	if err := q.MarkRulesCustomized(ctx, sqlcgen.MarkRulesCustomizedParams{OrgID: orgID, Mode: mode, UpdatedBy: by}); err != nil {
		return fmt.Errorf("storage: mark rules edited: %w", err)
	}
	return nil
}

func insertRule(ctx context.Context, q *sqlcgen.Queries, orgID, mode, by string, pos int32, r rules.Rule) (WorkspaceRule, error) {
	doc, err := json.Marshal(r)
	if err != nil {
		return WorkspaceRule{}, fmt.Errorf("storage: encode rule: %w", err)
	}
	row, err := q.InsertWorkspaceRule(ctx, sqlcgen.InsertWorkspaceRuleParams{
		ID: r.ID, OrgID: orgID, Mode: mode, Position: pos, Rule: doc, CreatedBy: by,
	})
	if err != nil {
		return WorkspaceRule{}, fmt.Errorf("storage: insert rule %s: %w", r.ID, err)
	}
	return ruleFromRow(row)
}

func ruleFromRow(row sqlcgen.WorkspaceRule) (WorkspaceRule, error) {
	var r rules.Rule
	if err := json.Unmarshal(row.Rule, &r); err != nil {
		return WorkspaceRule{}, fmt.Errorf("storage: decode rule %s: %w", row.ID, err)
	}
	r.ID = row.ID
	return WorkspaceRule{
		Rule: r, Position: row.Position, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt,
		UpdatedBy: row.UpdatedBy, UpdatedAt: row.UpdatedAt,
	}, nil
}

// CompanyList is a named list of companies, by email domain.
type CompanyList struct {
	ID        string
	Name      string
	Domains   []string
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ErrCompanyListName refuses a list named like another of the workspace's.
var ErrCompanyListName = errors.New("storage: the workspace already has a list with that name")

// CompanyLists returns a workspace's company lists by name.
func (s *Store) CompanyLists(ctx context.Context, orgID, mode string) ([]CompanyList, error) {
	rows, err := s.q.ListCompanyLists(ctx, sqlcgen.ListCompanyListsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list company lists: %w", err)
	}
	out := make([]CompanyList, len(rows))
	for i, row := range rows {
		out[i] = companyListFromRow(row)
	}
	return out, nil
}

// GetCompanyList reads one company list.
func (s *Store) GetCompanyList(ctx context.Context, id, orgID, mode string) (CompanyList, error) {
	row, err := s.q.GetCompanyList(ctx, sqlcgen.GetCompanyListParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return CompanyList{}, ErrNotFound
	}
	if err != nil {
		return CompanyList{}, fmt.Errorf("storage: get company list %s: %w", id, err)
	}
	return companyListFromRow(row), nil
}

// AddCompanyList saves a new company list.
func (s *Store) AddCompanyList(ctx context.Context, orgID, mode, by, name string, domains []string) (CompanyList, error) {
	row, err := s.q.InsertCompanyList(ctx, sqlcgen.InsertCompanyListParams{
		ID: ids.New("lst"), OrgID: orgID, Mode: mode, Name: name, Domains: nonNil(domains), CreatedBy: by,
	})
	if isUniqueViolation(err, "company_lists_org_id_mode_name_key") {
		return CompanyList{}, ErrCompanyListName
	}
	if err != nil {
		return CompanyList{}, fmt.Errorf("storage: insert company list: %w", err)
	}
	return companyListFromRow(row), nil
}

// UpdateCompanyList replaces a list's name and domains.
func (s *Store) UpdateCompanyList(ctx context.Context, id, orgID, mode, name string, domains []string) (CompanyList, error) {
	row, err := s.q.UpdateCompanyList(ctx, sqlcgen.UpdateCompanyListParams{ID: id, OrgID: orgID, Mode: mode, Name: name, Domains: nonNil(domains)})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return CompanyList{}, ErrNotFound
	case isUniqueViolation(err, "company_lists_org_id_mode_name_key"):
		return CompanyList{}, ErrCompanyListName
	case err != nil:
		return CompanyList{}, fmt.Errorf("storage: update company list %s: %w", id, err)
	}
	return companyListFromRow(row), nil
}

// DeleteCompanyList removes a list. Rules naming it then match no one on it.
func (s *Store) DeleteCompanyList(ctx context.Context, id, orgID, mode string) error {
	n, err := s.q.DeleteCompanyList(ctx, sqlcgen.DeleteCompanyListParams{ID: id, OrgID: orgID, Mode: mode})
	if err != nil {
		return fmt.Errorf("storage: delete company list %s: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CompanyListsFor maps each of these email domains to the lists it is on.
func (s *Store) CompanyListsFor(ctx context.Context, orgID, mode string, domains []string) (map[string][]string, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	rows, err := s.q.CompanyListsWithDomains(ctx, sqlcgen.CompanyListsWithDomainsParams{OrgID: orgID, Mode: mode, Domains: domains})
	if err != nil {
		return nil, fmt.Errorf("storage: company lists for domains: %w", err)
	}
	out := make(map[string][]string)
	for _, row := range rows {
		for _, d := range domains {
			if slices.Contains(row.Domains, d) {
				out[d] = append(out[d], row.ID)
			}
		}
	}
	return out, nil
}

func companyListFromRow(row sqlcgen.CompanyList) CompanyList {
	return CompanyList{
		ID: row.ID, Name: row.Name, Domains: slices.Clone(row.Domains), CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// RuleDecision is one time a rule stopped a change.
type RuleDecision struct {
	ID          string
	RuleID      string
	TaskID      string
	OperationID string
	EffectIndex *int32
	NeedID      string
	Outcome     string
	Resolution  string
	Summary     string
	// Remember are addresses that become known contacts once the ask is
	// approved.
	Remember   []string
	DecidedBy  string
	CreatedAt  time.Time
	ResolvedAt *time.Time
	// DecidedByName and JobTitle are read with a rule's recent decisions.
	DecidedByName string
	JobTitle      string
}

// RecordRuleDecision records a rule stopping a change. Recording the same
// effect twice keeps the first record, so a driver that re-proposes after a
// crash does not count a stop twice.
func (s *Store) RecordRuleDecision(ctx context.Context, orgID, mode string, d RuleDecision) error {
	return recordRuleDecision(ctx, s.q, orgID, mode, d)
}

func recordRuleDecision(ctx context.Context, q *sqlcgen.Queries, orgID, mode string, d RuleDecision) error {
	err := q.InsertRuleDecision(ctx, sqlcgen.InsertRuleDecisionParams{
		ID: ids.New("rdc"), OrgID: orgID, Mode: mode, RuleID: d.RuleID,
		TaskID: optional(d.TaskID), OperationID: optional(d.OperationID), EffectIndex: d.EffectIndex,
		NeedID: optional(d.NeedID), Outcome: d.Outcome, Summary: clipRunes(d.Summary, 500), Remember: nonNil(d.Remember),
	})
	if err != nil {
		return fmt.Errorf("storage: record rule decision: %w", err)
	}
	return nil
}

// resolveRuleDecision records how the ask a need carried ended. An approved
// ask about reaching people for the first time makes them known contacts. A
// need no rule raised has no decision to resolve.
func resolveRuleDecision(ctx context.Context, q *sqlcgen.Queries, needID, resolution, by string, at time.Time) error {
	row, err := q.ResolveRuleDecision(ctx, sqlcgen.ResolveRuleDecisionParams{
		Resolution: &resolution, DecidedBy: optional(by), ResolvedAt: &at, NeedID: &needID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("storage: resolve rule decision for %s: %w", needID, err)
	}
	if resolution != RuleApproved {
		return nil
	}
	return rememberContacts(ctx, q, row.OrgID, row.Mode, row.Remember)
}

// RuleDecisionCounts counts each rule's stops since a time, by outcome.
func (s *Store) RuleDecisionCounts(ctx context.Context, orgID, mode string, since time.Time) (map[string]map[string]int, error) {
	rows, err := s.q.RuleDecisionCounts(ctx, sqlcgen.RuleDecisionCountsParams{OrgID: orgID, Mode: mode, Since: since})
	if err != nil {
		return nil, fmt.Errorf("storage: count rule decisions: %w", err)
	}
	out := make(map[string]map[string]int)
	for _, row := range rows {
		if out[row.RuleID] == nil {
			out[row.RuleID] = make(map[string]int)
		}
		out[row.RuleID][row.Outcome] = int(row.N)
	}
	return out, nil
}

// RecentRuleDecisions returns a rule's latest stops, newest first.
func (s *Store) RecentRuleDecisions(ctx context.Context, orgID, mode, ruleID string, limit int32) ([]RuleDecision, error) {
	rows, err := s.q.RecentRuleDecisions(ctx, sqlcgen.RecentRuleDecisionsParams{OrgID: orgID, Mode: mode, RuleID: ruleID, RowLimit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: recent rule decisions: %w", err)
	}
	out := make([]RuleDecision, len(rows))
	for i, row := range rows {
		out[i] = RuleDecision{
			ID: row.ID, RuleID: row.RuleID, TaskID: deref(row.TaskID), OperationID: deref(row.OperationID),
			EffectIndex: row.EffectIndex, NeedID: deref(row.NeedID), Outcome: row.Outcome,
			Resolution: deref(row.Resolution), Summary: row.Summary, DecidedBy: deref(row.DecidedBy),
			CreatedAt: row.CreatedAt, ResolvedAt: row.ResolvedAt, DecidedByName: row.DecidedByName, JobTitle: row.JobTitle,
		}
	}
	return out, nil
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// JobRuleFacts is what the rules read about a job.
type JobRuleFacts struct {
	// OwnerUserID is the sign-in user id of the person who started the job;
	// empty for a job started with an API key.
	OwnerUserID string
	Teams       []string
	Due         *time.Time
}

// JobRuleFacts reads who started a task's job, when it is due and its
// owner's teams.
func (s *Store) JobRuleFacts(ctx context.Context, taskID string) (JobRuleFacts, error) {
	row, err := s.q.JobRuleFacts(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return JobRuleFacts{}, ErrNotFound
	}
	if err != nil {
		return JobRuleFacts{}, fmt.Errorf("storage: job rule facts %s: %w", taskID, err)
	}
	return JobRuleFacts{OwnerUserID: row.OwnerUserID, Teams: row.Teams, Due: row.Deadline}, nil
}

// ConnectedAccount is who an active connection acts as.
type ConnectedAccount struct {
	Connector string
	Account   string
}

// ConnectedAccounts lists who the workspace's active connections act as.
func (s *Store) ConnectedAccounts(ctx context.Context, orgID, mode string) ([]ConnectedAccount, error) {
	rows, err := s.q.ConnectedAccounts(ctx, sqlcgen.ConnectedAccountsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: connected accounts: %w", err)
	}
	out := make([]ConnectedAccount, len(rows))
	for i, r := range rows {
		out[i] = ConnectedAccount{Connector: r.ConnectorID, Account: r.Account}
	}
	return out, nil
}

// ClaimedEmailDomains lists the sending domains the workspace owns.
func (s *Store) ClaimedEmailDomains(ctx context.Context, orgID, mode string) ([]string, error) {
	out, err := s.q.ClaimedEmailDomains(ctx, sqlcgen.ClaimedEmailDomainsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: claimed email domains: %w", err)
	}
	return out, nil
}

// KnownContacts returns which of these canonical addresses Shadway has been
// in touch with.
func (s *Store) KnownContacts(ctx context.Context, orgID, mode string, values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out, err := s.q.KnownContactValues(ctx, sqlcgen.KnownContactValuesParams{OrgID: orgID, Mode: mode, Values: values})
	if err != nil {
		return nil, fmt.Errorf("storage: known contacts: %w", err)
	}
	return out, nil
}

// RememberContacts records canonical addresses Shadway has contacted, so a
// rule about reaching someone for the first time no longer matches them.
func (s *Store) RememberContacts(ctx context.Context, orgID, mode string, values []string) error {
	return rememberContacts(ctx, s.q, orgID, mode, values)
}

func rememberContacts(ctx context.Context, q *sqlcgen.Queries, orgID, mode string, values []string) error {
	for _, v := range values {
		kind := "email"
		if !strings.Contains(v, "@") {
			kind = "phone"
		}
		err := q.RememberContact(ctx, sqlcgen.RememberContactParams{
			ContactID: ids.New("ctc"), OrgID: orgID, Mode: mode, Kind: kind, Value: v, IdentityID: ids.New("cid"),
		})
		if err != nil {
			return fmt.Errorf("storage: remember contact: %w", err)
		}
	}
	return nil
}

// PersonNames maps sign-in user ids to the names the workspace knows them by.
func (s *Store) PersonNames(ctx context.Context, orgID string, userIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(userIDs))
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.q.PersonNames(ctx, sqlcgen.PersonNamesParams{OrgID: orgID, UserIds: userIDs})
	if err != nil {
		return nil, fmt.Errorf("storage: person names: %w", err)
	}
	for _, r := range rows {
		out[r.UserID] = r.DisplayName
	}
	return out, nil
}

// ContactNames maps canonical addresses to the names of the contacts who
// have them, where a name is known.
func (s *Store) ContactNames(ctx context.Context, orgID, mode string, values []string) (map[string]string, error) {
	out := make(map[string]string, len(values))
	if len(values) == 0 {
		return out, nil
	}
	rows, err := s.q.ContactNames(ctx, sqlcgen.ContactNamesParams{OrgID: orgID, Mode: mode, Values: values})
	if err != nil {
		return nil, fmt.Errorf("storage: contact names: %w", err)
	}
	for _, r := range rows {
		out[r.Value] = r.DisplayName
	}
	return out, nil
}

// RecordRuleCheck keeps the facts a change was checked against, for replaying
// a rule someone is writing over recent work.
func (s *Store) RecordRuleCheck(ctx context.Context, orgID, mode, taskID string, facts []byte, at time.Time) error {
	err := s.q.InsertRuleCheck(ctx, sqlcgen.InsertRuleCheckParams{
		ID: ids.New("rck"), OrgID: orgID, Mode: mode, TaskID: optional(taskID), Facts: facts, CheckedAt: at,
	})
	if err != nil {
		return fmt.Errorf("storage: record rule check: %w", err)
	}
	return nil
}

// RecentRuleChecks returns the facts of changes checked since a time, newest
// first, at most limit.
func (s *Store) RecentRuleChecks(ctx context.Context, orgID, mode string, since time.Time, limit int32) ([][]byte, error) {
	out, err := s.q.RecentRuleChecks(ctx, sqlcgen.RecentRuleChecksParams{OrgID: orgID, Mode: mode, Since: since, RowLimit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: recent rule checks: %w", err)
	}
	return out, nil
}

// Person is someone signed in to a workspace.
type Person struct {
	UserID string
	Name   string
}

// WorkspacePeople lists the people signed in to a workspace, by name.
func (s *Store) WorkspacePeople(ctx context.Context, orgID string) ([]Person, error) {
	rows, err := s.q.WorkspacePeople(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("storage: workspace people: %w", err)
	}
	out := make([]Person, len(rows))
	for i, r := range rows {
		out[i] = Person{UserID: r.UserID, Name: r.DisplayName}
	}
	return out, nil
}

// MandateRuleFacts reads who started a job and their teams, by mandate.
func (s *Store) MandateRuleFacts(ctx context.Context, orgID, mode, mandateID string) (JobRuleFacts, error) {
	row, err := s.q.MandateRuleFacts(ctx, sqlcgen.MandateRuleFactsParams{MandateID: mandateID, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return JobRuleFacts{}, ErrNotFound
	}
	if err != nil {
		return JobRuleFacts{}, fmt.Errorf("storage: mandate rule facts %s: %w", mandateID, err)
	}
	return JobRuleFacts{OwnerUserID: row.OwnerUserID, Teams: row.Teams, Due: row.Deadline}, nil
}

// RulesForNeeds maps each need a workspace rule raised to that rule's id.
// Needs no rule raised are left out.
func (s *Store) RulesForNeeds(ctx context.Context, orgID string, needIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(needIDs))
	if len(needIDs) == 0 {
		return out, nil
	}
	rows, err := s.q.RulesForNeeds(ctx, sqlcgen.RulesForNeedsParams{OrgID: orgID, NeedIds: needIDs})
	if err != nil {
		return nil, fmt.Errorf("storage: rules for needs: %w", err)
	}
	for _, r := range rows {
		out[r.NeedID] = r.RuleID
	}
	return out, nil
}
