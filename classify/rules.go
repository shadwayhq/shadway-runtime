package classify

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// RulesStepJudgment answers the effect-class question from the words on the
// control, without a model. It is what a deployment with no judge configured
// runs, so turning the judge off is never less safe than before the judge
// existed: it keeps the behavior of the word lists it replaced, with phrases
// matched on word boundaries so "Postal code" is not "post", "Design" is not
// "sign", and "Sign in" is a sign-in rather than a signature.
//
// It answers with confidence 1 when a phrase matched (or, for a plain link, from
// its address) and 0 when nothing did. The decision table asks about an
// unresolved form submission and gates any other unresolved step as
// potentially consequential, exactly as the lexicon did. It never answers
// the on-task question: word lists cannot judge task relevance, and the table
// reads a rules judgment without one.
func RulesStepJudgment(ev StepEvidence) shadway.Judgment {
	class, confident := rulesClass(ev)
	conf := 0.0
	if confident {
		conf = 1
	}
	return shadway.Judgment{
		Source: shadway.JudgmentRules,
		Answers: []shadway.Answer{{
			QuestionID: QuestionStepClass, Kind: shadway.QuestionChoice, Choice: string(class),
			Probabilities: map[string]float64{string(class): conf}, Confidence: conf,
		}},
	}
}

func rulesClass(ev StepEvidence) (StepClass, bool) {
	if _, ok := plainLink(ev); ok {
		// A plain link's text is page copy ("Postgres design tips" is not a
		// signature); what a GET does is in its address, which the floor reads.
		return Floor(ev), true
	}
	text := tokens(ev.Name + " " + ev.NearbyText + " " + ev.Target)
	name := tokens(ev.Name + " " + ev.Target)
	switch {
	case containsAny(name, rulesSignIn):
		return StepSignIn, true
	case containsAny(text, rulesPay):
		return StepPay, true
	case containsAny(text, rulesDelete):
		return StepDelete, true
	case containsAny(text, rulesAgree):
		return StepAgree, true
	case containsAny(text, rulesSend):
		return StepSend, true
	case containsAny(name, rulesReversible):
		return StepReversibleChange, true
	case containsAny(name, rulesNavigate) && !ev.submitsPost():
		return StepNavigate, true
	default:
		// Nothing named it. The table asks when it submits a form and otherwise
		// lets the guard gate it as potentially consequential, as before.
		return StepReversibleChange, false
	}
}

// The fallback phrase lists, matched as whole words. Kept deliberately close to
// the lists they replace so the no-judge behavior does not drift.
var (
	rulesSignIn     = phrases("sign in", "log in", "login", "sign on", "signin")
	rulesPay        = phrases("pay", "pay now", "purchase", "buy", "buy now", "place order", "checkout", "check out", "add payment", "add card", "transfer", "send money", "donate", "complete order", "confirm order", "subscribe and pay")
	rulesDelete     = phrases("delete", "terminate", "remove", "close account", "deactivate", "unsubscribe", "cancel policy", "cancel subscription", "cancel plan", "cancel membership", "cancel order")
	rulesAgree      = phrases("accept", "enroll", "agree", "i agree", "sign", "authorize", "opt in", "activate", "subscribe", "confirm")
	rulesSend       = phrases("send", "reply", "post", "publish", "comment", "submit message", "send message")
	rulesReversible = phrases("save", "save draft", "update preference", "apply changes", "add to cart", "add to list")
	rulesNavigate   = phrases("next", "continue", "back", "close", "menu", "search", "filter", "show", "view", "open", "expand", "collapse", "edit", "more", "previous", "settings")
)

func phrases(list ...string) [][]string {
	out := make([][]string, 0, len(list))
	for _, p := range list {
		out = append(out, strings.Fields(p))
	}
	return out
}
