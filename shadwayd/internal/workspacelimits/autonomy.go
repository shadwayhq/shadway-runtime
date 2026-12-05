package workspacelimits

import (
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// Sentence renders a rule the way the dashboard shows it, from its fields
// alone: "Shadway may use email.send without asking when it reaches only
// internal recipients." currency is the unit of its amount bounds.
func Sentence(r shadway.AutonomyRule, currency string) string {
	target := "use " + r.Action
	if !strings.Contains(r.Action, ".") {
		target = "take any " + r.Action + " action"
	}
	var b strings.Builder
	if r.Effect == shadway.AutonomyAsk {
		b.WriteString("Shadway always asks before it may ")
		b.WriteString(target)
	} else {
		b.WriteString("Shadway may ")
		b.WriteString(target)
		b.WriteString(" without asking")
	}
	var conditions []string
	if len(r.Recipients) > 0 {
		classes := make([]string, len(r.Recipients))
		for i, c := range r.Recipients {
			classes[i] = string(c)
		}
		slices.Sort(classes)
		verb := "when it reaches any "
		if r.Effect == shadway.AutonomyRun {
			verb = "when it reaches only "
		}
		conditions = append(conditions, verb+joinOr(classes)+" recipients")
	}
	switch {
	case r.MinAmountMinor != nil && r.MaxAmountMinor != nil:
		conditions = append(conditions, "for amounts from "+FormatMoney(*r.MinAmountMinor, currency)+" to "+FormatMoney(*r.MaxAmountMinor, currency))
	case r.MaxAmountMinor != nil:
		conditions = append(conditions, "for amounts up to "+FormatMoney(*r.MaxAmountMinor, currency))
	case r.MinAmountMinor != nil:
		conditions = append(conditions, "for amounts of "+FormatMoney(*r.MinAmountMinor, currency)+" or more")
	}
	if len(r.ContentTypes) > 0 {
		kinds := make([]string, len(r.ContentTypes))
		for i, c := range r.ContentTypes {
			kinds[i] = strings.ReplaceAll(string(c), "_", " ")
		}
		slices.Sort(kinds)
		verb := "when it carries any "
		if r.Effect == shadway.AutonomyRun {
			verb = "when it carries only "
		}
		conditions = append(conditions, verb+joinOr(kinds))
	}
	if len(conditions) > 0 {
		b.WriteString(" ")
		b.WriteString(strings.Join(conditions, ", "))
	}
	b.WriteString(".")
	return b.String()
}

func joinOr(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	default:
		return strings.Join(items[:len(items)-1], ", ") + " or " + items[len(items)-1]
	}
}
