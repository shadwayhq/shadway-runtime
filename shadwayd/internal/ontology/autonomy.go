package ontology

import (
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// compileAutonomy maps authority.approval.autonomy onto the signed escalation.
// Every rule must carry an id by now (the service assigns missing ones before
// the authority is stored), name an action inside a granted capability, and
// bound money only in the mandate's spend currency.
func compileAutonomy(a gen.Authority, namespaces []string) ([]shadway.AutonomyRule, error) {
	if a.Approval == nil || a.Approval.Autonomy == nil || len(*a.Approval.Autonomy) == 0 {
		return nil, nil
	}
	currency := ""
	if a.Spend != nil {
		currency = strings.ToLower(a.Spend.Maximum.Currency)
	}
	rules := make([]shadway.AutonomyRule, 0, len(*a.Approval.Autonomy))
	seen := make(map[string]struct{}, len(*a.Approval.Autonomy))
	for i, spec := range *a.Approval.Autonomy {
		path := fmt.Sprintf("authority.approval.autonomy[%d]", i)
		rule, ruleCurrency, err := CompileAutonomyRule(spec, path)
		if err != nil {
			return nil, err
		}
		if rule.ID == "" {
			return nil, paramErr(path+".id", "is required")
		}
		if _, dup := seen[rule.ID]; dup {
			return nil, paramErr(path+".id", fmt.Sprintf("%q is used by another rule", rule.ID))
		}
		seen[rule.ID] = struct{}{}
		namespace, _, _ := strings.Cut(rule.Action, ".")
		if !slices.Contains(namespaces, namespace) {
			return nil, paramErr(path+".action", fmt.Sprintf("%q is not within the mandate's capabilities", rule.Action))
		}
		if ruleCurrency != "" && currency != "" && ruleCurrency != currency {
			return nil, paramErr(path+".amount.currency", "must be the mandate's spend currency, "+currency)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// CompileAutonomyRule maps one public rule onto the runtime's, returning the
// currency its amount bounds are in (empty without bounds). It checks the
// rule on its own; scope checks are the caller's.
func CompileAutonomyRule(spec gen.AutonomyRuleSpec, path string) (shadway.AutonomyRule, string, error) {
	rule := shadway.AutonomyRule{
		Effect: shadway.AutonomyEffect(spec.Effect),
		Action: strings.TrimSpace(spec.Action),
	}
	if spec.Id != nil {
		rule.ID = *spec.Id
	}
	if rule.Effect != shadway.AutonomyRun && rule.Effect != shadway.AutonomyAsk {
		return shadway.AutonomyRule{}, "", paramErr(path+".effect", "must be run or ask")
	}
	namespace, verb, dotted := strings.Cut(rule.Action, ".")
	if namespace == "" || (dotted && verb == "") || strings.ContainsAny(rule.Action, " \t\n") {
		return shadway.AutonomyRule{}, "", paramErr(path+".action", "must be a capability such as email or an action such as email.send")
	}
	if spec.Recipients != nil {
		for _, r := range *spec.Recipients {
			rule.Recipients = append(rule.Recipients, shadway.RecipientClass(r))
		}
	}
	if spec.ContentTypes != nil {
		for _, c := range *spec.ContentTypes {
			rule.ContentTypes = append(rule.ContentTypes, shadway.ContentType(c))
		}
	}
	currency := ""
	if spec.Amount != nil && (spec.Amount.Minimum != nil || spec.Amount.Maximum != nil) {
		currency = strings.ToLower(spec.Amount.Currency)
		rule.MinAmountMinor = spec.Amount.Minimum
		rule.MaxAmountMinor = spec.Amount.Maximum
	}
	check := shadway.Mandate{Escalation: shadway.Escalation{Autonomy: []shadway.AutonomyRule{withID(rule)}}}
	if err := check.Validate(); err != nil {
		return shadway.AutonomyRule{}, "", paramErr(path, strings.TrimPrefix(err.Error(), "mandate: "))
	}
	return rule, currency, nil
}

// withID stands in an id so a rule can be validated before it has one.
func withID(r shadway.AutonomyRule) shadway.AutonomyRule {
	if r.ID == "" {
		r.ID = "unsaved"
	}
	return r
}

// AutonomySpecView renders a runtime rule in its public form.
func AutonomySpecView(r shadway.AutonomyRule, currency string) gen.AutonomyRuleSpec {
	spec := gen.AutonomyRuleSpec{Effect: gen.AutonomyRuleSpecEffect(r.Effect), Action: r.Action}
	if r.ID != "" {
		id := r.ID
		spec.Id = &id
	}
	recipients := make([]gen.AutonomyRuleSpecRecipients, len(r.Recipients))
	for i, c := range r.Recipients {
		recipients[i] = gen.AutonomyRuleSpecRecipients(c)
	}
	spec.Recipients = &recipients
	contents := make([]gen.AutonomyRuleSpecContentTypes, len(r.ContentTypes))
	for i, c := range r.ContentTypes {
		contents[i] = gen.AutonomyRuleSpecContentTypes(c)
	}
	spec.ContentTypes = &contents
	if r.MinAmountMinor != nil || r.MaxAmountMinor != nil {
		spec.Amount = &gen.AutonomyAmountRange{Minimum: r.MinAmountMinor, Maximum: r.MaxAmountMinor, Currency: currency}
	}
	return spec
}
