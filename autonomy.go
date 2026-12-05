package shadway

import (
	"fmt"
	"slices"
	"strings"
)

// AutonomyEffect is what an autonomy rule does to a matching action.
type AutonomyEffect string

// Autonomy effects.
const (
	// AutonomyRun lets a matching action that the mandate lists under
	// Escalation.RequireApproval run without asking. It never lifts any other
	// escalation (spend threshold, failure run) and never grants an action the
	// allow rules do not.
	AutonomyRun AutonomyEffect = "run"
	// AutonomyAsk makes a matching action always pause for a person.
	AutonomyAsk AutonomyEffect = "ask"
)

// RecipientClass is how well the principal knows who an action reaches. The
// values match the action card's recipient classes.
type RecipientClass string

// Recipient classes.
const (
	RecipientInternal RecipientClass = "internal"
	RecipientKnown    RecipientClass = "known"
	RecipientNew      RecipientClass = "new"
)

// ContentType is a kind of content an action carries.
type ContentType string

// Content types an autonomy rule can name.
const (
	// ContentText is ordinary content; every action carries it.
	ContentText ContentType = "text"
	// ContentPersonalData is a value labelled non-public, or a protected
	// value the action would disclose.
	ContentPersonalData ContentType = "personal_data"
)

const maxAutonomyRules = 100

// AutonomyRule is one signed sentence rule, such as "Shadway may send email to
// internal recipients without asking" or "Always ask before any payment over
// $500". It is built only from action-card fields — the action, who it
// reaches, how much money it moves and what content it carries — never from
// free text, so the gateway can decide it without interpreting language.
//
// Matching is fail-safe in both directions. A run rule matches only when every
// fact it names is known to hold; an ask rule matches when any fact it names
// might hold. An action whose recipient class cannot be pinned down is
// therefore never covered by a run rule for known contacts, and always caught
// by an ask rule for them.
type AutonomyRule struct {
	ID     string         `json:"id"`
	Effect AutonomyEffect `json:"effect"`
	// Action is an action name ("email.send") or a capability namespace
	// ("email"), which covers every action in it.
	Action string `json:"action"`
	// Recipients, when set, limits the rule to actions reaching only these
	// classes (run) or any of them (ask).
	Recipients []RecipientClass `json:"recipients,omitempty"`
	// MinAmountMinor and MaxAmountMinor bound the money the action declares,
	// inclusive, in minor units of the mandate's currency. A rule with a
	// bound matches only actions that declare an amount.
	MinAmountMinor *int64 `json:"min_amount_minor,omitempty"`
	MaxAmountMinor *int64 `json:"max_amount_minor,omitempty"`
	// ContentTypes, when set, limits the rule to actions carrying only these
	// kinds of content (run) or any of them (ask).
	ContentTypes []ContentType `json:"content_types,omitempty"`
}

// AutonomyFacts are the action-card facts an autonomy rule reads. Recipient
// and content facts are sets of what might be true: an unknown is listed as
// every value it could be.
type AutonomyFacts struct {
	Action       string
	Recipients   []RecipientClass
	AmountMinor  int64
	HasAmount    bool
	ContentTypes []ContentType
}

// FactsOf derives an action's autonomy facts from what the runtime knows
// about it. An action with no audience reaches nobody outside; one with an
// audience may reach a known contact or a new one — telling them apart needs
// the principal's contacts, so until the action card records a class both
// stay possible. Content is text, plus personal data when any argument is
// labelled non-public or a protected value would be disclosed.
func FactsOf(a Action) AutonomyFacts {
	f := AutonomyFacts{Action: a.Name, ContentTypes: []ContentType{ContentText}}
	if len(a.Audience) == 0 {
		f.Recipients = []RecipientClass{RecipientInternal}
	} else {
		f.Recipients = []RecipientClass{RecipientKnown, RecipientNew}
	}
	if amount, ok := actionAmountMinor(a); ok {
		f.AmountMinor, f.HasAmount = amount, true
	}
	personal := len(a.PendingProtectedDisclosures) > 0 || len(a.ProtectedDisclosures) > 0
	for _, label := range a.ParamLabels {
		if label.Normalized().Confidentiality != ConfidentialityPublic {
			personal = true
		}
	}
	if personal {
		f.ContentTypes = append(f.ContentTypes, ContentPersonalData)
	}
	return f
}

// Covers reports whether the rule's action names the action.
func (r AutonomyRule) Covers(action string) bool {
	if r.Action == action {
		return true
	}
	return !strings.Contains(r.Action, ".") && strings.HasPrefix(action, r.Action+".")
}

// Matches reports whether the rule applies to an action with these facts,
// under the fail-safe reading for the rule's effect.
func (r AutonomyRule) Matches(f AutonomyFacts) bool {
	if !r.Covers(f.Action) {
		return false
	}
	if r.MinAmountMinor != nil || r.MaxAmountMinor != nil {
		if !f.HasAmount {
			return false
		}
		if r.MinAmountMinor != nil && f.AmountMinor < *r.MinAmountMinor {
			return false
		}
		if r.MaxAmountMinor != nil && f.AmountMinor > *r.MaxAmountMinor {
			return false
		}
	}
	if len(r.Recipients) > 0 && !r.setMatches(len(f.Recipients), func(i int) bool {
		return slices.Contains(r.Recipients, f.Recipients[i])
	}) {
		return false
	}
	if len(r.ContentTypes) > 0 && !r.setMatches(len(f.ContentTypes), func(i int) bool {
		return slices.Contains(r.ContentTypes, f.ContentTypes[i])
	}) {
		return false
	}
	return true
}

// setMatches applies the effect's reading to a set of possible facts: every
// possibility must be named for a run rule, any for an ask rule.
func (r AutonomyRule) setMatches(n int, named func(int) bool) bool {
	if n == 0 {
		return r.Effect == AutonomyAsk
	}
	for i := range n {
		if named(i) != (r.Effect == AutonomyRun) {
			return r.Effect == AutonomyAsk
		}
	}
	return r.Effect == AutonomyRun
}

// AsksFirst reports the first ask rule matching the action.
func (e Escalation) AsksFirst(a Action) (AutonomyRule, bool) {
	f := FactsOf(a)
	for _, r := range e.Autonomy {
		if r.Effect == AutonomyAsk && r.Matches(f) {
			return r, true
		}
	}
	return AutonomyRule{}, false
}

// RunsWithoutAsking reports whether a run rule lifts the action's
// RequireApproval entry.
func (e Escalation) RunsWithoutAsking(a Action) bool {
	f := FactsOf(a)
	for _, r := range e.Autonomy {
		if r.Effect == AutonomyRun && r.Matches(f) {
			return true
		}
	}
	return false
}

// validateAutonomy rejects rules the gateway could not enforce as written.
func validateAutonomy(rules []AutonomyRule, capabilities []string) error {
	if len(rules) > maxAutonomyRules {
		return fmt.Errorf("at most %d autonomy rules", maxAutonomyRules)
	}
	seen := make(map[string]struct{}, len(rules))
	for i, r := range rules {
		if r.ID == "" {
			return fmt.Errorf("autonomy rule %d has no id", i)
		}
		if _, dup := seen[r.ID]; dup {
			return fmt.Errorf("autonomy rule %q listed twice", r.ID)
		}
		seen[r.ID] = struct{}{}
		if r.Effect != AutonomyRun && r.Effect != AutonomyAsk {
			return fmt.Errorf("autonomy rule %q has unknown effect %q", r.ID, r.Effect)
		}
		namespace, _, _ := strings.Cut(r.Action, ".")
		if namespace == "" || strings.HasSuffix(r.Action, ".") {
			return fmt.Errorf("autonomy rule %q action %q is not a capability or capability.verb", r.ID, r.Action)
		}
		if len(capabilities) > 0 && !slices.Contains(capabilities, namespace) {
			return fmt.Errorf("autonomy rule %q action %q is outside the granted capabilities", r.ID, r.Action)
		}
		for _, c := range r.Recipients {
			if c != RecipientInternal && c != RecipientKnown && c != RecipientNew {
				return fmt.Errorf("autonomy rule %q has unknown recipient class %q", r.ID, c)
			}
		}
		for _, c := range r.ContentTypes {
			if c != ContentText && c != ContentPersonalData {
				return fmt.Errorf("autonomy rule %q has unknown content type %q", r.ID, c)
			}
		}
		if (r.MinAmountMinor != nil && *r.MinAmountMinor < 0) || (r.MaxAmountMinor != nil && *r.MaxAmountMinor < 0) {
			return fmt.Errorf("autonomy rule %q amount bounds must be non-negative", r.ID)
		}
		if r.MinAmountMinor != nil && r.MaxAmountMinor != nil && *r.MinAmountMinor > *r.MaxAmountMinor {
			return fmt.Errorf("autonomy rule %q minimum amount exceeds its maximum", r.ID)
		}
	}
	return nil
}
