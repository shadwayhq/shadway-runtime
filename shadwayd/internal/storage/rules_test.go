package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
)

func TestWorkspaceRulesSeedStarterOnFirstEdit(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	starter := rules.Starter(org, "live")

	got, customized, err := s.WorkspaceRules(ctx, org, "live")
	tNoErr(t, err)
	tOK(t, !(customized))
	tLen(t, got, 0)

	added := rules.Rule{
		ID: ids.New("rul"), Outcome: rules.Ask, Activities: []rules.Activity{rules.Book},
		Conditions: rules.Conditions{AfterJobDue: true}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner},
	}
	w, err := s.AddWorkspaceRule(ctx, org, "live", "usr_a", added, starter)
	tNoErr(t, err)
	tEq(t, int32(len(starter)), w.Position, "the new rule goes after the starter rules it was written over")

	got, customized, err = s.WorkspaceRules(ctx, org, "live")
	tNoErr(t, err)
	tOK(t, customized)
	tLen(t, got, len(starter)+1)
	tEq(t, starter[0], got[0].Rule)
	tEq(t, added, got[len(got)-1].Rule)

	// Later edits don't seed again.
	added.Conditions = rules.Conditions{}
	_, err = s.UpdateWorkspaceRule(ctx, org, "live", "usr_b", added, starter)
	tNoErr(t, err)
	tNoErr(t, s.DeleteWorkspaceRule(ctx, org, "live", "usr_b", starter[0].ID, starter))
	got, _, err = s.WorkspaceRules(ctx, org, "live")
	tNoErr(t, err)
	tLen(t, got, len(starter))
	tEq(t, rules.Conditions{}, got[len(got)-1].Rule.Conditions)

	tErrIs(t, s.DeleteWorkspaceRule(ctx, org, "live", "usr_b", starter[0].ID, starter), ErrNotFound)
	_, err = s.UpdateWorkspaceRule(ctx, org, "test", "usr_b", added, rules.Starter(org, "test"))
	tErrIs(t, err, ErrNotFound, "rules are per mode")
}

func TestCompanyLists(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)

	l, err := s.AddCompanyList(ctx, org, "live", "usr_a", "Competitors", []string{"rival.com", "other.io"})
	tNoErr(t, err)
	_, err = s.AddCompanyList(ctx, org, "live", "usr_a", "Competitors", nil)
	tOK(t, errors.Is(err, ErrCompanyListName))

	on, err := s.CompanyListsFor(ctx, org, "live", []string{"rival.com", "acme.com"})
	tNoErr(t, err)
	tEq(t, map[string][]string{"rival.com": {l.ID}}, on)

	_, err = s.UpdateCompanyList(ctx, l.ID, org, "live", "Rivals", []string{"acme.com"})
	tNoErr(t, err)
	on, err = s.CompanyListsFor(ctx, org, "live", []string{"rival.com", "acme.com"})
	tNoErr(t, err)
	tEq(t, map[string][]string{"acme.com": {l.ID}}, on)

	tNoErr(t, s.DeleteCompanyList(ctx, l.ID, org, "live"))
	tErrIs(t, s.DeleteCompanyList(ctx, l.ID, org, "live"), ErrNotFound)
}

func TestRuleDecisionsCountOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	since := time.Now().Add(-time.Hour)

	idx := int32(0)
	d := RuleDecision{RuleID: "rul_x", OperationID: ids.New("op"), EffectIndex: &idx, Outcome: RuleRefused, Summary: "call at 7:40"}
	tNoErr(t, s.RecordRuleDecision(ctx, org, "live", d))
	tNoErr(t, s.RecordRuleDecision(ctx, org, "live", d), "a re-proposed effect is recorded once")
	tNoErr(t, s.RecordRuleDecision(ctx, org, "live", RuleDecision{RuleID: "rul_x", Outcome: RuleHeld}))

	counts, err := s.RuleDecisionCounts(ctx, org, "live", since)
	tNoErr(t, err)
	tEq(t, map[string]map[string]int{"rul_x": {RuleRefused: 1, RuleHeld: 1}}, counts)

	recent, err := s.RecentRuleDecisions(ctx, org, "live", "rul_x", 10)
	tNoErr(t, err)
	tLen(t, recent, 2)

	// An ask a rule raised names the rule; others name none.
	tNoErr(t, s.RecordRuleDecision(ctx, org, "live", RuleDecision{RuleID: "rul_ask", NeedID: "ond_1", Outcome: RuleAsked}))
	byNeed, err := s.RulesForNeeds(ctx, org, []string{"ond_1", "ond_other"})
	tNoErr(t, err)
	tEq(t, map[string]string{"ond_1": "rul_ask"}, byNeed)
}
