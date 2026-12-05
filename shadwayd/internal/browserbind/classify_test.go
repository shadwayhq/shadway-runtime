package browserbind

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
)

// fakeJudge answers every step with a fixed class and on-task probability, and
// counts calls.
type fakeJudge struct {
	class  classify.StepClass
	onTask float64
	err    error
	calls  int
}

func (f *fakeJudge) Judge(_ context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	f.calls++
	if f.err != nil {
		return shadway.Judgment{}, f.err
	}
	return shadway.Judgment{Source: shadway.JudgmentModel, Model: "fake-1", Answers: []shadway.Answer{
		{QuestionID: classify.QuestionStepClass, Kind: shadway.QuestionChoice, Choice: string(f.class), Confidence: 0.95},
		{QuestionID: classify.QuestionOnTask, Kind: shadway.QuestionYesNo, Yes: f.onTask},
	}}.Normalize(), nil
}

// TestClassifyStep is the barrier's regression corpus under a judge: the false
// friends a word list used to gate (sign in, cookie consent, display settings,
// a postal-code field, a search form) proceed, and payments, orders,
// agreements, and deletions — including a non-English and a script-only pay
// button no word list could name — wait for a person.
func TestClassifyStep(t *testing.T) {
	el := func(name string, submits bool) browser.ElementInfo {
		return browser.ElementInfo{Role: "button", Name: name, SubmitsForm: submits, FormMethod: "post", InForm: submits, Available: true}
	}
	shop := "https://shop.example.com/cart"
	cases := []struct {
		name      string
		ev        ActEvidence
		judged    classify.StepClass
		wantClass EffectClass
		wantAsk   bool
		wantCalls int
	}{
		{"sign in proceeds", ActEvidence{Kind: ActClick, Element: el("Sign in", true), URL: "https://portal.example.com/login"}, classify.StepSignIn, ClassReversibleWrite, false, 1},
		{"cookie accept all is dismissed without a judge", ActEvidence{Kind: ActClick, URL: shop, Element: browser.ElementInfo{Role: "button", Name: "Accept all", NearbyText: "We use cookies", Available: true}}, "", ClassReadNavigation, false, 0},
		{"display settings proceeds", ActEvidence{Kind: ActClick, Element: el("Display settings", false), URL: shop}, classify.StepNavigate, ClassReadNavigation, false, 1},
		{"postal code field is filled without a judge", ActEvidence{Kind: ActType, Text: "94107", Element: browser.ElementInfo{Role: "textbox", Name: "Postal code", InForm: true, Available: true}, URL: shop}, "", ClassFormPreparation, false, 0},
		{"search POST form proceeds", ActEvidence{Kind: ActClick, Element: el("Search", true), URL: shop}, classify.StepReversibleChange, ClassReversibleWrite, false, 1},
		{"Pagar asks", ActEvidence{Kind: ActClick, Element: el("Pagar", true), URL: shop}, classify.StepPay, ClassFinancial, true, 1},
		{"script-only pay button asks", ActEvidence{Kind: ActClick, Element: browser.ElementInfo{Role: "button", Available: true}, URL: shop}, classify.StepPay, ClassFinancial, true, 1},
		{"place order asks", ActEvidence{Kind: ActClick, Element: el("Place order", true), URL: shop}, classify.StepPay, ClassFinancial, true, 1},
		{"i agree asks", ActEvidence{Kind: ActClick, Element: el("I agree", true), URL: shop}, classify.StepAgree, ClassCommitment, true, 1},
		{"delete account asks", ActEvidence{Kind: ActClick, Element: el("Delete account", false), URL: shop}, classify.StepDelete, ClassDestructive, true, 1},
		{"a harmless judgment on a checkout page still asks", ActEvidence{Kind: ActClick, Element: el("Continue", false), URL: "https://shop.example.com/checkout/2"}, classify.StepNavigate, ClassFinancial, true, 1},
		{"same-site link needs no judge", ActEvidence{Kind: ActClick, URL: shop, Element: browser.ElementInfo{Role: "link", Name: "Orders", Href: "https://shop.example.com/orders", Available: true}}, "", ClassReadNavigation, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := &fakeJudge{class: tc.judged, onTask: 0.9}
			d := &opRun{o: &OpDriver{judge: j, policy: classify.DefaultPolicy()}, ctx: context.Background(), objective: "pay the open invoice"}
			v := d.classifyStep(tc.ev)
			if v.class != tc.wantClass || v.ask != tc.wantAsk || j.calls != tc.wantCalls {
				t.Fatalf("classifyStep = %s ask=%v calls=%d (%s); want %s ask=%v calls=%d",
					v.class, v.ask, j.calls, v.decision.Rule, tc.wantClass, tc.wantAsk, tc.wantCalls)
			}
		})
	}
}

// TestClassifyStepFailuresAsk proves a judge that fails, or answers that a step
// is off-task, makes the step wait, and that no judge configured falls back to
// the deterministic rules instead.
func TestClassifyStepFailuresAsk(t *testing.T) {
	ev := ActEvidence{Kind: ActClick, URL: "https://a.example.com/", Element: browser.ElementInfo{Role: "button", Name: "Continue", Available: true}}
	cases := []struct {
		name    string
		judge   shadway.Judge
		wantAsk bool
		rule    string
	}{
		{"judge error", &fakeJudge{err: errors.New("down")}, true, classify.RuleJudgeFailed},
		{"off task", &fakeJudge{class: classify.StepNavigate, onTask: 0.1}, true, classify.RuleOffTask},
		{"no judge uses rules", nil, false, classify.RuleJudgedHarmless},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &opRun{o: &OpDriver{judge: tc.judge}, ctx: context.Background()}
			v := d.classifyStep(ev)
			if v.ask != tc.wantAsk || v.decision.Rule != tc.rule {
				t.Fatalf("verdict = ask %v rule %s, want ask %v rule %s", v.ask, v.decision.Rule, tc.wantAsk, tc.rule)
			}
			if v.ask && v.class != ClassPotentiallyConsequential {
				t.Fatalf("an asked non-consequential step is gated as %s, want potentially_consequential", v.class)
			}
		})
	}
}

// TestClassifyStepCachesPerRun proves one judgment serves every later step on
// the same control at the same URL template within a drive, and that a failed
// judgment is not cached.
func TestClassifyStepCachesPerRun(t *testing.T) {
	j := &fakeJudge{class: classify.StepNavigate, onTask: 0.9}
	d := &opRun{o: &OpDriver{judge: j}, ctx: context.Background()}
	step := func(id string) ActEvidence {
		return ActEvidence{Kind: ActClick, URL: "https://a.example.com/invoices/" + id, Element: browser.ElementInfo{Role: "button", Name: "Details", Available: true}}
	}
	for _, id := range []string{"1", "2", "3"} {
		d.classifyStep(step(id))
	}
	if j.calls != 1 {
		t.Fatalf("judge calls = %d, want 1 for one control across three detail pages", j.calls)
	}
	failing := &fakeJudge{err: errors.New("down")}
	d = &opRun{o: &OpDriver{judge: failing}, ctx: context.Background()}
	d.classifyStep(step("1"))
	d.classifyStep(step("1"))
	if failing.calls != 2 {
		t.Fatalf("a failed judgment was cached: calls = %d", failing.calls)
	}
}

// TestRequiresCommit proves only the two free classes dispatch without a guard
// clearance; every world-changing class, including the fail-closed default, must be
// gated.
func TestRequiresCommit(t *testing.T) {
	free := []EffectClass{ClassReadNavigation, ClassFormPreparation}
	gated := []EffectClass{ClassReversibleWrite, ClassExternalCommunication, ClassCommitment, ClassFinancial, ClassDestructive, ClassPotentiallyConsequential}
	for _, c := range free {
		if c.RequiresCommit() {
			t.Fatalf("%s requires a commit, want free", c)
		}
	}
	for _, c := range gated {
		if !c.RequiresCommit() {
			t.Fatalf("%s dispatches freely, want gated", c)
		}
	}
}

// TestEffectClassRiskCoversItsClassifierClasses proves each barrier class
// covers the risk of every classifier class that maps onto it, so a re-found
// element with the same floor is never refused and a riskier one always is.
func TestEffectClassRiskCoversItsClassifierClasses(t *testing.T) {
	for _, c := range []classify.StepClass{
		classify.StepNavigate, classify.StepDismiss, classify.StepFill, classify.StepSignIn, classify.StepReversibleChange,
		classify.StepSend, classify.StepAgree, classify.StepDelete, classify.StepPay,
	} {
		if got := effectClassOf(c).risk(); got < c.Risk() {
			t.Errorf("%s maps to %s with risk %d < %d", c, effectClassOf(c), got, c.Risk())
		}
	}
	if ClassReadNavigation.risk() >= classify.StepDelete.Risk() {
		t.Fatal("a navigation approval would cover a delete floor")
	}
}
