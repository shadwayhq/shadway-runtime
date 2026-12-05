package workspacelimits

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestSentenceReadsTheRuleBack(t *testing.T) {
	max, min := int64(50000), int64(100000)
	cases := []struct {
		rule shadway.AutonomyRule
		want string
	}{
		{rule: shadway.AutonomyRule{Effect: shadway.AutonomyRun, Action: "email.send"},
			want: "Shadway may use email.send without asking."},
		{rule: shadway.AutonomyRule{Effect: shadway.AutonomyRun, Action: "email.send", Recipients: []shadway.RecipientClass{shadway.RecipientKnown, shadway.RecipientInternal}, MaxAmountMinor: &max},
			want: "Shadway may use email.send without asking when it reaches only internal or known recipients, for amounts up to $500.00."},
		{rule: shadway.AutonomyRule{Effect: shadway.AutonomyAsk, Action: "payments", MinAmountMinor: &min, ContentTypes: []shadway.ContentType{shadway.ContentPersonalData}},
			want: "Shadway always asks before it may take any payments action for amounts of $1000.00 or more, when it carries any personal data."},
	}
	for _, tc := range cases {
		if got := Sentence(tc.rule, "usd"); got != tc.want {
			t.Errorf("Sentence = %q\n want %q", got, tc.want)
		}
	}
}
