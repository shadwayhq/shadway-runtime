package operation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
)

// fakeRules returns a fixed ruling and records what it was asked.
type fakeRules struct {
	ruling     rules.Ruling
	err        error
	first      []string
	got        rulecheck.Request
	remembered []string
}

func (f *fakeRules) Check(_ context.Context, req rulecheck.Request) (rulecheck.Result, error) {
	f.got = req
	return rulecheck.Result{Ruling: f.ruling, FirstContacts: f.first, OwnerUserID: "usr_owner"}, f.err
}

func (f *fakeRules) Remember(_ context.Context, _, _ string, addresses []string) error {
	f.remembered = append(f.remembered, addresses...)
	return nil
}

func TestGuardAppliesWorkspaceRules(t *testing.T) {
	ask := rules.Rule{ID: "rul_ask", Outcome: rules.Ask, Activities: []rules.Activity{rules.Message}, Answerer: &rules.Answerer{Kind: rules.AnswererJobOwner}}
	never := rules.Rule{ID: "rul_never", Outcome: rules.Never, Activities: []rules.Activity{rules.Delete}, Instead: rules.InsteadSkip, Note: "Archive it instead."}
	hold := rules.Rule{ID: "rul_hold", Outcome: rules.Never, Activities: []rules.Activity{rules.Call}, Instead: rules.InsteadWait}
	until := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	proposal := EffectProposal{
		Kind: "send", Audience: []string{"a@b.com"},
		Spec: shadway.ActionSpec{Name: "phone.call/say", Effect: shadway.EffectWrite},
	}

	cases := []struct {
		name        string
		ruling      rules.Ruling
		err         error
		wantVerdict shadway.Verdict
		wantReason  string
		wantRoute   bool
		wantDefer   bool
	}{
		{name: "runs", wantVerdict: shadway.Allow},
		{name: "asks the job owner", ruling: rules.Ruling{Outcome: rules.Ask, Rule: &ask}, wantVerdict: shadway.Pause, wantReason: "rule:rul_ask", wantRoute: true},
		{name: "refuses", ruling: rules.Ruling{Outcome: rules.Never, Rule: &never}, wantVerdict: shadway.Deny, wantReason: "rule:rul_never"},
		{name: "holds", ruling: rules.Ruling{Outcome: rules.Never, Rule: &hold, Until: until}, wantVerdict: shadway.Allow, wantReason: "rule:rul_hold", wantDefer: true},
		{name: "unreadable rules fail closed", err: errors.New("db down"), wantVerdict: shadway.Deny, wantReason: reasonRuleUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checker := &fakeRules{ruling: tc.ruling, err: tc.err, first: []string{"a@b.com"}}
			g := NewGuard(fakeAuthorizer{mandate: allowingMandate("phone.call/say")}, realClock{}).WithRules(checker)
			dec := g.Assess(context.Background(), guardOp(), proposal)
			tEq(t, tc.wantVerdict, dec.Verdict, dec.Reason)
			if tc.wantReason != "" {
				tEq(t, tc.wantReason, dec.Reason)
			}
			tEq(t, tc.wantRoute, dec.Route != nil)
			tEq(t, tc.wantDefer, !dec.DeferUntil.IsZero())
			if tc.wantRoute {
				tEq(t, shadway.Assignee{Kind: shadway.AssigneePerson, Ref: "usr_owner"}, dec.Route.Assignee)
				tEq(t, []string{"a@b.com"}, dec.FirstContacts)
			}
			if tc.name == "runs" {
				tEq(t, []string{"a@b.com"}, checker.remembered, "contacting someone without asking makes them known")
			}
			if tc.name == "refuses" {
				tHas(t, dec.Explanation, "Archive it instead.")
			}
		})
	}
}

func TestGuardDescribesBuiltInEffects(t *testing.T) {
	checker := &fakeRules{}
	g := NewGuard(fakeAuthorizer{mandate: allowingMandate("phone.call/commit")}, realClock{}).WithRules(checker)
	g.Assess(context.Background(), guardOp(), EffectProposal{
		Kind: "commit", Audience: []string{"+15551230000"}, AmountMinor: 500,
		Spec: shadway.ActionSpec{Name: "phone.call/commit", Effect: shadway.EffectWrite},
	})
	tEqNow(t, "phone", checker.got.Effect.App)
	tEq(t, []rules.Activity{rules.Agree}, checker.got.Effect.Activities)
	tEq(t, []string{"+15551230000"}, checker.got.Effect.Addresses)
	tEq(t, int64(500), checker.got.AmountMinor)
	tEq(t, "tsk_guard", checker.got.TaskID)
}

func TestGuardLeavesAskFirstToRulesWhenTheDriverDescribesTheEffect(t *testing.T) {
	g := NewGuard(fakeAuthorizer{mandate: allowingMandate()}, realClock{}).WithRules(&fakeRules{})
	p := EffectProposal{
		Kind: "submit", GrantedBy: "phone.call", AskFirst: true,
		Spec: shadway.ActionSpec{Name: "browser.run/financial", Effect: shadway.EffectWrite},
	}
	m := allowingMandate("phone.call")
	g.mandates = fakeAuthorizer{mandate: m}
	tEq(t, shadway.Pause, g.Assess(context.Background(), guardOp(), p).Verdict, "undescribed: the driver's policy asks")
	p.Rules = &rules.Effect{App: "browser", Activities: []rules.Activity{rules.Pay}}
	tEq(t, shadway.Allow, g.Assess(context.Background(), guardOp(), p).Verdict, "described: the rules decide, and none matched")
}
