// Package ruleview renders a workspace rule as the API shows it, for the
// Rules endpoints and for a rule Shadway proposes in a conversation, so both
// read the same.
package ruleview

import (
	"slices"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func answererView(a *rules.Answerer) *gen.RuleAnswerer {
	if a == nil {
		return nil
	}
	out := &gen.RuleAnswerer{Kind: gen.RuleAnswererKind(a.Kind)}
	switch a.Kind {
	case rules.AnswererPerson:
		out.Person = &a.Ref
	case rules.AnswererTeam:
		out.Team = &a.Ref
	}
	return out
}

// Project is a rule as the API returns it.
func Project(read service.RuleRead, mode string) gen.Rule {
	r := read.Rule
	out := gen.Rule{
		Id: r.ID, Object: gen.RuleObjectRule, Outcome: gen.RuleOutcome(r.Outcome), Sentence: read.Sentence,
		Answerer: answererView(r.Answerer), Backup: answererView(r.Backup),
		Counts: gen.RuleCounts{
			Asked: read.Counts[storage.RuleAsked], Held: read.Counts[storage.RuleHeld], Refused: read.Counts[storage.RuleRefused],
		},
		Starter: read.Starter, CreatedAt: read.CreatedAt, UpdatedAt: read.UpdatedAt, Livemode: mode == "live",
		InsteadText: nilEmpty(read.InsteadText), ScopeText: nilEmpty(read.ScopeText),
		AnswererText: nilEmpty(read.AnswererText), Note: nilEmpty(r.Note),
	}
	if r.Off {
		out.Off = &r.Off
	}
	if len(read.Parts) > 0 {
		parts := make([]gen.RuleSentencePart, len(read.Parts))
		for i, part := range read.Parts {
			parts[i] = gen.RuleSentencePart{Text: part.Text}
			if part.Kind != rules.PartText {
				kind := gen.RuleSentencePartKind(part.Kind)
				parts[i].Kind = &kind
			}
		}
		out.SentenceParts = &parts
	}
	for _, a := range r.Activities {
		out.Activities = append(out.Activities, gen.RuleActivity(a))
	}
	if len(r.Apps) > 0 {
		apps := slices.Clone(r.Apps)
		out.Apps = &apps
	}
	if r.Instead != "" {
		instead := gen.RuleInstead(r.Instead)
		out.Instead = &instead
	}
	out.Conditions = conditionsView(r.Conditions)
	if len(r.Scope.People)+len(r.Scope.Teams) > 0 {
		out.Scope = &gen.RuleScope{People: nilSlice(r.Scope.People), Teams: nilSlice(r.Scope.Teams)}
	}
	if read.Recent != nil {
		recent := make([]gen.RuleDecision, len(read.Recent))
		for i, d := range read.Recent {
			recent[i] = gen.RuleDecision{
				Object: gen.RuleDecisionObjectRuleDecision, Outcome: gen.RuleDecisionOutcome(d.Outcome), Summary: d.Summary,
				Mandate: nilEmpty(d.TaskID), Operation: nilEmpty(d.OperationID), DecidedBy: nilEmpty(d.DecidedBy),
				DecidedByName: nilEmpty(d.DecidedByName), JobTitle: nilEmpty(d.JobTitle),
				CreatedAt: d.CreatedAt, ResolvedAt: d.ResolvedAt,
			}
			if d.Resolution != "" {
				res := gen.RuleDecisionResolution(d.Resolution)
				recent[i].Resolution = &res
			}
		}
		out.Recent = &recent
	}
	return out
}

func conditionsView(c rules.Conditions) *gen.RuleConditions {
	out := gen.RuleConditions{}
	empty := true
	if c.AfterJobDue {
		t := true
		out.AfterJobDue, empty = &t, false
	}
	if len(c.OnCalendarsOf) > 0 {
		emails := make([]openapi_types.Email, len(c.OnCalendarsOf))
		for i, e := range c.OnCalendarsOf {
			emails[i] = openapi_types.Email(e)
		}
		out.OnCalendarsOf, empty = &emails, false
	}
	if h := c.Outside; h != nil {
		out.OutsideHours, empty = &gen.RuleHours{Of: gen.RuleHoursOf(h.Of), StartMinute: h.StartMinute, EndMinute: h.EndMinute, TimeZone: nilEmpty(h.TimeZone)}, false
	}
	if r := c.Reaching; r != nil {
		out.Reaching, empty = &gen.RuleReaching{Outside: trueOrNil(r.Outside), FirstTime: trueOrNil(r.FirstTime), Lists: nilSlice(r.Lists)}, false
	}
	if a := c.Amount; a != nil {
		out.Amount, empty = &gen.RuleAmount{Currency: a.Currency, Min: a.Min, Max: a.Max}, false
	}
	if empty {
		return nil
	}
	return &out
}

func trueOrNil(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

func nilEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilSlice[T any](s []T) *[]T {
	if len(s) == 0 {
		return nil
	}
	c := slices.Clone(s)
	return &c
}
