package shadway

import (
	"strings"
	"testing"
)

func i64(v int64) *int64 { return &v }

func TestAutonomyRuleMatchingIsFailSafe(t *testing.T) {
	internalEmail := Action{Name: "email.send"}
	externalEmail := Action{Name: "email.send", Audience: []string{"ap@vendor.com"}}
	payment := Action{Name: "payments.pay", Params: map[string]any{"amount_minor": float64(40000)}}
	personal := Action{Name: "email.send", ParamLabels: map[string]SecurityLabel{"body": {Confidentiality: ConfidentialityPrivate}}}
	cases := []struct {
		name   string
		rule   AutonomyRule
		action Action
		want   bool
	}{
		{name: "namespace covers its actions", rule: AutonomyRule{Effect: AutonomyRun, Action: "email"}, action: externalEmail, want: true},
		{name: "namespace is not a prefix match", rule: AutonomyRule{Effect: AutonomyRun, Action: "email"}, action: Action{Name: "emailer.send"}, want: false},
		{name: "run to internal covers no audience", rule: AutonomyRule{Effect: AutonomyRun, Action: "email.send", Recipients: []RecipientClass{RecipientInternal}}, action: internalEmail, want: true},
		// Known cannot be told from new without the card, so a run rule for
		// known contacts never covers an external send...
		{name: "run to known misses an unplaced audience", rule: AutonomyRule{Effect: AutonomyRun, Action: "email.send", Recipients: []RecipientClass{RecipientKnown}}, action: externalEmail, want: false},
		// ...and an ask rule for them always catches it.
		{name: "ask for known catches an unplaced audience", rule: AutonomyRule{Effect: AutonomyAsk, Action: "email.send", Recipients: []RecipientClass{RecipientKnown}}, action: externalEmail, want: true},
		{name: "run for anyone outside", rule: AutonomyRule{Effect: AutonomyRun, Action: "email.send", Recipients: []RecipientClass{RecipientKnown, RecipientNew}}, action: externalEmail, want: true},
		{name: "run under a ceiling", rule: AutonomyRule{Effect: AutonomyRun, Action: "payments.pay", MaxAmountMinor: i64(50000)}, action: payment, want: true},
		{name: "run over a ceiling", rule: AutonomyRule{Effect: AutonomyRun, Action: "payments.pay", MaxAmountMinor: i64(10000)}, action: payment, want: false},
		{name: "amount bound needs a declared amount", rule: AutonomyRule{Effect: AutonomyRun, Action: "email.send", MaxAmountMinor: i64(10000)}, action: internalEmail, want: false},
		{name: "ask above a floor", rule: AutonomyRule{Effect: AutonomyAsk, Action: "payments", MinAmountMinor: i64(30000)}, action: payment, want: true},
		{name: "text-only run misses personal data", rule: AutonomyRule{Effect: AutonomyRun, Action: "email.send", ContentTypes: []ContentType{ContentText}}, action: personal, want: false},
		{name: "ask on personal data catches it", rule: AutonomyRule{Effect: AutonomyAsk, Action: "email.send", ContentTypes: []ContentType{ContentPersonalData}}, action: personal, want: true},
		{name: "ask on personal data ignores plain text", rule: AutonomyRule{Effect: AutonomyAsk, Action: "email.send", ContentTypes: []ContentType{ContentPersonalData}}, action: internalEmail, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rule.Matches(FactsOf(tc.action)); got != tc.want {
				t.Fatalf("Matches = %v, want %v (facts %+v)", got, tc.want, FactsOf(tc.action))
			}
		})
	}
}

func TestAutonomyRulesValidate(t *testing.T) {
	ok := AutonomyRule{ID: "aur_1", Effect: AutonomyRun, Action: "email.send"}
	cases := []struct {
		name    string
		rules   []AutonomyRule
		caps    []string
		wantErr string
	}{
		{name: "valid", rules: []AutonomyRule{ok}, caps: []string{"email"}},
		{name: "outside grant", rules: []AutonomyRule{ok}, caps: []string{"sms"}, wantErr: "outside the granted"},
		{name: "duplicate id", rules: []AutonomyRule{ok, ok}, wantErr: "twice"},
		{name: "bad effect", rules: []AutonomyRule{{ID: "a", Effect: "maybe", Action: "email"}}, wantErr: "unknown effect"},
		{name: "bad class", rules: []AutonomyRule{{ID: "a", Effect: AutonomyAsk, Action: "email", Recipients: []RecipientClass{"vip"}}}, wantErr: "recipient class"},
		{name: "inverted bounds", rules: []AutonomyRule{{ID: "a", Effect: AutonomyAsk, Action: "pay", MinAmountMinor: i64(5), MaxAmountMinor: i64(1)}}, wantErr: "exceeds"},
		{name: "blank action", rules: []AutonomyRule{{ID: "a", Effect: AutonomyAsk, Action: ".send"}}, wantErr: "not a capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAutonomy(tc.rules, tc.caps)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
