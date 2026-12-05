package ontology

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// compileAllowRules synthesizes the mandate's allow list: one rule per action in
// the granted vocabulary, then the caller's hard rules attached as param
// constraints on the actions they name. Every action in a granted capability is
// allowed by default; authority.rules narrow specific actions, they do not grant
// new ones — the vocabulary is the grant, the rules are the bounds.
//
// The result is sorted by action name so the signed bytes do not depend on
// catalog iteration order.
func compileAllowRules(caps []Capability, hard *[]gen.AuthorityRule) ([]shadway.Rule, error) {
	byAction := make(map[string]*shadway.Rule)
	actionsByNS := make(map[string][]string)
	for _, c := range caps {
		for _, a := range c.Actions {
			if _, seen := byAction[a.Name]; seen {
				continue
			}
			byAction[a.Name] = &shadway.Rule{
				ID:           "allow-" + a.Name,
				Action:       a.Name,
				SpendBearing: a.SpendBearing,
			}
			actionsByNS[c.Namespace] = append(actionsByNS[c.Namespace], a.Name)
		}
	}

	if hard != nil {
		for i, r := range *hard {
			if err := attachHardRule(i, r, byAction, actionsByNS); err != nil {
				return nil, err
			}
		}
	}

	rules := make([]shadway.Rule, 0, len(byAction))
	for _, r := range byAction {
		rules = append(rules, *r)
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].Action < rules[j].Action })
	return rules, nil
}

// attachHardRule folds one public authority rule into the allow rules it governs.
// A rule that names an action bounds exactly that action; a rule with no action
// bounds every action in its capability. Referencing a capability the mandate did
// not grant, or an action outside it, is a caller error surfaced against the
// offending field.
func attachHardRule(i int, r gen.AuthorityRule, byAction map[string]*shadway.Rule, actionsByNS map[string][]string) error {
	path := fmt.Sprintf("authority.rules[%d]", i)
	targets, ok := actionsByNS[r.Capability]
	if !ok {
		return paramErr(path+".capability", fmt.Sprintf("capability %q is not granted by this mandate", r.Capability))
	}
	if r.Action != nil {
		if !contains(targets, *r.Action) {
			return paramErr(path+".action", fmt.Sprintf("action %q is not in capability %q", *r.Action, r.Capability))
		}
		targets = []string{*r.Action}
	}

	constraints, err := compileConstraints(path+".where", derefConstraints(r.Where))
	if err != nil {
		return err
	}
	if len(constraints) == 0 {
		return nil
	}
	for _, name := range targets {
		rule := byAction[name]
		for _, c := range constraints {
			if hasConstraintKey(rule.Constraints, c.Key) {
				return paramErr(path+".where", fmt.Sprintf("action %q already has a check on %q", name, c.Key))
			}
			rule.Constraints = append(rule.Constraints, c)
		}
	}
	return nil
}

// Default read and retrieval budgets a source-granting mandate earns when it
// does not set its own. A mandate that grants evidence sources is
// investigation-shaped: it reads and retrieves widely, so leaving those budgets
// at zero (unbounded) would be the wrong default, and forcing every author to
// name them would be friction. These are deliberately generous — they exist to
// stop a runaway, not to shape normal work — and an explicit field always wins.
const (
	defaultMaxReadActions           = 200
	defaultMaxRetrievals            = 60
	defaultMaxRetrievalSpendNanoUSD = 2_000_000_000 // $2.00
)

// compileLimits maps the quantitative ceilings — spend cap, action count, read
// and retrieval budgets, per-capability action/rate limits, and the wall-clock
// quiet window — into the runtime's Limits and Escalation. namespaces is the
// mandate's granted namespaces in signed order, so per-capability limits emit
// deterministically. grantsSources reports whether the mandate grants any
// evidence source, which decides whether the read and retrieval budgets get
// their generous defaults.
func compileLimits(a gen.Authority, namespaces []string, grantsSources bool) (shadway.Limits, shadway.Escalation, error) {
	var limits shadway.Limits
	var esc shadway.Escalation

	if a.MaximumActions != nil {
		if *a.MaximumActions < 0 {
			return limits, esc, paramErr("authority.maximum_actions", "must not be negative")
		}
		limits.MaxActions = *a.MaximumActions
	}

	if err := compileReadBudgets(a, &limits, grantsSources); err != nil {
		return limits, esc, err
	}

	if a.Spend != nil {
		if a.Spend.Maximum.Amount < 0 {
			return limits, esc, paramErr("authority.spend.maximum", "must not be negative")
		}
		limits.MaxSpendMinor = a.Spend.Maximum.Amount
		if t := a.Spend.ApprovalThreshold; t != nil {
			if t.Currency != a.Spend.Maximum.Currency {
				return limits, esc, paramErr("authority.spend.approval_threshold",
					"must use the same currency as the maximum")
			}
			if t.Amount < 0 {
				return limits, esc, paramErr("authority.spend.approval_threshold", "must not be negative")
			}
			if t.Amount >= a.Spend.Maximum.Amount {
				return limits, esc, paramErr("authority.spend.approval_threshold",
					"must be below the maximum")
			}
			esc.SpendAboveMinor = t.Amount
		}
	}

	perCap, err := compilePerCapability(a, namespaces)
	if err != nil {
		return limits, esc, err
	}
	limits.PerCapability = perCap

	required, err := compileRequireApproval(a, namespaces)
	if err != nil {
		return limits, esc, err
	}
	esc.RequireApproval = required
	return limits, esc, nil
}

// compileReadBudgets maps the read-action and retrieval ceilings. An explicit
// field always wins; otherwise a mandate that grants evidence sources earns the
// generous defaults above, and a mandate that grants none is left unbounded here
// (it retrieves nothing, so a retrieval budget would be inert). The OpenAPI
// schema already floors each field at 1, but issuance re-checks for a negative
// so a hand-built authority can never seal an inert or fail-open budget.
func compileReadBudgets(a gen.Authority, limits *shadway.Limits, grantsSources bool) error {
	switch {
	case a.MaximumReadActions != nil:
		if *a.MaximumReadActions < 0 {
			return paramErr("authority.maximum_read_actions", "must not be negative")
		}
		limits.MaxReadActions = *a.MaximumReadActions
	case grantsSources:
		limits.MaxReadActions = defaultMaxReadActions
	}

	switch {
	case a.MaximumRetrievals != nil:
		if *a.MaximumRetrievals < 0 {
			return paramErr("authority.maximum_retrievals", "must not be negative")
		}
		limits.MaxRetrievals = *a.MaximumRetrievals
	case grantsSources:
		limits.MaxRetrievals = defaultMaxRetrievals
	}

	switch {
	case a.MaximumRetrievalSpendNanoUsd != nil:
		if *a.MaximumRetrievalSpendNanoUsd < 0 {
			return paramErr("authority.maximum_retrieval_spend_nano_usd", "must not be negative")
		}
		limits.MaxRetrievalSpendNanoUSD = *a.MaximumRetrievalSpendNanoUsd
	case grantsSources:
		limits.MaxRetrievalSpendNanoUSD = defaultMaxRetrievalSpendNanoUSD
	}
	return nil
}

// compileRequireApproval maps authority.approval.required_for onto the signed
// escalation. Each name must be an action inside a granted namespace: an
// approval requirement on something the mandate cannot authorize at all would
// be inert, and a caller who wrote one has misunderstood their own authority,
// which is worth a 400 rather than silence. The list is sorted so the signed
// bytes do not depend on request order.
func compileRequireApproval(a gen.Authority, namespaces []string) ([]string, error) {
	if a.Approval == nil || a.Approval.RequiredFor == nil {
		return nil, nil
	}
	granted := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		granted[ns] = struct{}{}
	}
	seen := make(map[string]struct{}, len(*a.Approval.RequiredFor))
	out := make([]string, 0, len(*a.Approval.RequiredFor))
	for _, name := range *a.Approval.RequiredFor {
		ns := (shadway.Action{Name: name}).Capability()
		if ns == "" {
			return nil, paramErr("authority.approval.required_for",
				fmt.Sprintf("%q is not an action name (capability.verb)", name))
		}
		if _, ok := granted[ns]; !ok {
			return nil, paramErr("authority.approval.required_for",
				fmt.Sprintf("%q is not within the mandate's capabilities", name))
		}
		if _, dup := seen[name]; dup {
			return nil, paramErr("authority.approval.required_for", fmt.Sprintf("%q is listed twice", name))
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// compilePerCapability merges the per-capability action/rate limits with the
// authority-wide quiet window. Quiet hours are one policy that applies to every
// granted capability, so each namespace it touches earns a per-capability limit
// even when it has no count or rate ceiling of its own.
func compilePerCapability(a gen.Authority, namespaces []string) ([]shadway.CapabilityLimit, error) {
	granted := make(map[string]struct{}, len(namespaces))
	for _, ns := range namespaces {
		granted[ns] = struct{}{}
	}

	byNS := make(map[string]*shadway.CapabilityLimit)
	limitOf := func(ns string) *shadway.CapabilityLimit {
		cl, ok := byNS[ns]
		if !ok {
			cl = &shadway.CapabilityLimit{Capability: ns}
			byNS[ns] = cl
		}
		return cl
	}

	if a.CapabilityLimits != nil {
		for i, cl := range *a.CapabilityLimits {
			path := fmt.Sprintf("authority.capability_limits[%d]", i)
			if _, ok := granted[cl.Capability]; !ok {
				return nil, paramErr(path+".capability",
					fmt.Sprintf("capability %q is not granted by this mandate", cl.Capability))
			}
			if _, seen := byNS[cl.Capability]; seen {
				return nil, paramErr(path+".capability", fmt.Sprintf("duplicate limit for %q", cl.Capability))
			}
			dst := limitOf(cl.Capability)
			if cl.MaximumActions != nil {
				if *cl.MaximumActions < 0 {
					return nil, paramErr(path+".maximum_actions", "must not be negative")
				}
				dst.MaxActions = *cl.MaximumActions
			}
			if cl.Rate != nil {
				window, err := parseInterval(cl.Rate.Interval)
				if err != nil {
					return nil, paramErr(path+".rate.interval", err.Error())
				}
				if cl.Rate.Maximum <= 0 {
					return nil, paramErr(path+".rate.maximum", "must be positive")
				}
				dst.MaxPerWindow = cl.Rate.Maximum
				dst.Window = window
			}
			if dst.MaxActions == 0 && dst.MaxPerWindow == 0 {
				return nil, paramErr(path, "must set maximum_actions or rate")
			}
		}
	}

	if a.QuietHours != nil {
		quiet, err := compileQuietHours(*a.QuietHours)
		if err != nil {
			return nil, err
		}
		// Quiet hours are authority-wide: apply the window to every granted
		// namespace, creating a limit for namespaces that had none.
		for _, ns := range namespaces {
			limitOf(ns).Quiet = quiet
		}
	}

	out := make([]shadway.CapabilityLimit, 0, len(byNS))
	for _, ns := range namespaces {
		if cl, ok := byNS[ns]; ok {
			out = append(out, *cl)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// compileQuietHours parses the public HH:MM/timezone/weekday window into the
// runtime's minute-of-day form. Weekdays name the days the restriction APPLIES;
// other days are unrestricted (the semantics fixed in Runtime PR d).
func compileQuietHours(q gen.QuietHours) (*shadway.QuietHours, error) {
	start, err := parseClock(q.Start)
	if err != nil {
		return nil, paramErr("authority.quiet_hours.start", err.Error())
	}
	end, err := parseClock(q.End)
	if err != nil {
		return nil, paramErr("authority.quiet_hours.end", err.Error())
	}
	if q.Timezone == "" {
		return nil, paramErr("authority.quiet_hours.timezone", "is required")
	}
	if _, err := time.LoadLocation(q.Timezone); err != nil {
		return nil, paramErr("authority.quiet_hours.timezone", fmt.Sprintf("unknown timezone %q", q.Timezone))
	}
	out := &shadway.QuietHours{StartMinute: start, EndMinute: end, TimeZone: q.Timezone}
	if q.Weekdays != nil {
		days := make([]time.Weekday, 0, len(*q.Weekdays))
		seen := make(map[time.Weekday]struct{})
		for _, w := range *q.Weekdays {
			day, ok := weekday(w)
			if !ok {
				return nil, paramErr("authority.quiet_hours.weekdays", fmt.Sprintf("unknown weekday %q", w))
			}
			if _, dup := seen[day]; dup {
				return nil, paramErr("authority.quiet_hours.weekdays", fmt.Sprintf("duplicate weekday %q", w))
			}
			seen[day] = struct{}{}
			days = append(days, day)
		}
		out.Days = days
	}
	return out, nil
}

// compileSuccess maps the public success criteria to the runtime's Success
// constraints — bounds on VERIFIED world facts checked before a mandate is booked
// complete.
func compileSuccess(criteria *[]gen.SuccessCriterion) ([]shadway.Constraint, error) {
	if criteria == nil || len(*criteria) == 0 {
		return nil, nil
	}
	out := make([]shadway.Constraint, 0, len(*criteria))
	seen := make(map[string]struct{})
	for i, sc := range *criteria {
		path := fmt.Sprintf("authority.success_criteria[%d]", i)
		if sc.Fact == "" {
			return nil, paramErr(path+".fact", "is required")
		}
		if _, dup := seen[sc.Fact]; dup {
			return nil, paramErr(path+".fact", fmt.Sprintf("duplicate check on fact %q", sc.Fact))
		}
		seen[sc.Fact] = struct{}{}
		c, err := numericConstraint(path, sc.Fact, sc.Min, sc.Max, sc.OneOf, sc.Equals)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// compileConstraints maps a rule's public param checks to runtime constraints.
func compileConstraints(path string, checks []gen.ParameterConstraint) ([]shadway.Constraint, error) {
	if len(checks) == 0 {
		return nil, nil
	}
	out := make([]shadway.Constraint, 0, len(checks))
	for i, pc := range checks {
		at := fmt.Sprintf("%s[%d]", path, i)
		if pc.Param == "" {
			return nil, paramErr(at+".param", "is required")
		}
		c, err := numericConstraint(at, pc.Param, pc.Min, pc.Max, pc.OneOf, pc.Equals)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// numericConstraint builds one runtime constraint from the shared min/max/one_of/
// equals vocabulary, enforcing the contract's "at least one operator" rule and the
// runtime's finite, ordered-bounds invariants up front so a bad bound is a 400 at
// the named field, never an opaque validation failure after the fact. equals is
// modeled as a single-member one_of — the runtime has no separate equality
// operator, and a one-element set is exactly equality.
func numericConstraint(path, key string, minBound, maxBound *float32, oneOf *[]interface{}, equals interface{}) (shadway.Constraint, error) {
	c := shadway.Constraint{Key: key}
	set := false
	if minBound != nil {
		v := float64(*minBound)
		c.Min = &v
		set = true
	}
	if maxBound != nil {
		v := float64(*maxBound)
		c.Max = &v
		set = true
	}
	if c.Min != nil && c.Max != nil && *c.Min > *c.Max {
		return shadway.Constraint{}, paramErr(path, "min must not exceed max")
	}
	if oneOf != nil && len(*oneOf) > 0 {
		c.OneOf = append(c.OneOf, *oneOf...)
		set = true
	}
	if equals != nil {
		c.OneOf = append(c.OneOf, equals)
		set = true
	}
	if !set {
		return shadway.Constraint{}, paramErr(path, "give at least one of min, max, one_of, or equals")
	}
	return c, nil
}

// parseInterval reads a rolling-window interval like "1h" or "7d". Go's duration
// parser lacks day and week units the contract advertises, so this handles the
// single-unit tokens the contract defines rather than the full grammar.
func parseInterval(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("is required")
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i == len(s) {
		return 0, fmt.Errorf("must be a number followed by a unit, e.g. 1h or 7d")
	}
	n, err := strconv.Atoi(s[:i])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("must be a positive whole number of units")
	}
	unit := map[string]time.Duration{
		"s": time.Second,
		"m": time.Minute,
		"h": time.Hour,
		"d": 24 * time.Hour,
		"w": 7 * 24 * time.Hour,
	}[s[i:]]
	if unit == 0 {
		return 0, fmt.Errorf("unit must be one of s, m, h, d, w")
	}
	return time.Duration(n) * unit, nil
}

// parseClock reads a 24-hour "HH:MM" into minutes since midnight. "24:00" is
// accepted as the exclusive end of a day, matching the runtime's [0,1440] range.
func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, fmt.Errorf("must be HH:MM")
	}
	hour, err := strconv.Atoi(h)
	if err != nil || hour < 0 || hour > 24 {
		return 0, fmt.Errorf("hour must be 00–24")
	}
	minute, err := strconv.Atoi(m)
	if err != nil || minute < 0 || minute > 59 {
		return 0, fmt.Errorf("minute must be 00–59")
	}
	total := hour*60 + minute
	if total > 24*60 {
		return 0, fmt.Errorf("must not exceed 24:00")
	}
	return total, nil
}

func weekday(w gen.QuietHoursWeekdays) (time.Weekday, bool) {
	switch w {
	case gen.Sunday:
		return time.Sunday, true
	case gen.Monday:
		return time.Monday, true
	case gen.Tuesday:
		return time.Tuesday, true
	case gen.Wednesday:
		return time.Wednesday, true
	case gen.Thursday:
		return time.Thursday, true
	case gen.Friday:
		return time.Friday, true
	case gen.Saturday:
		return time.Saturday, true
	}
	return 0, false
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

func hasConstraintKey(cs []shadway.Constraint, key string) bool {
	for _, c := range cs {
		if c.Key == key {
			return true
		}
	}
	return false
}

func derefConstraints(p *[]gen.ParameterConstraint) []gen.ParameterConstraint {
	if p == nil {
		return nil
	}
	return *p
}
