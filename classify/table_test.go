package classify

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func button(name string, submits bool) StepEvidence {
	return StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: name, InForm: submits, SubmitsForm: submits, FormMethod: "post", PageURL: "https://shop.example.com/cart"}
}

func judged(class StepClass, conf, onTask float64) *shadway.Judgment {
	j := shadway.Judgment{Source: shadway.JudgmentModel, Model: "test-1", Answers: []shadway.Answer{
		{QuestionID: QuestionStepClass, Kind: shadway.QuestionChoice, Choice: string(class), Confidence: conf},
		{QuestionID: QuestionOnTask, Kind: shadway.QuestionYesNo, Yes: onTask},
	}}.Normalize()
	return &j
}

func TestFastPath(t *testing.T) {
	link := func(href string) StepEvidence {
		return StepEvidence{Kind: ActClick, Available: true, Role: "link", Name: "Invoices", Href: href, PageURL: "https://app.example.com/home"}
	}
	cases := []struct {
		name string
		ev   StepEvidence
		want StepClass
		ok   bool
	}{
		{"scroll", StepEvidence{Kind: ActScroll}, StepNavigate, true},
		{"type into postal code", StepEvidence{Kind: ActType, Available: true, Role: "textbox", Name: "Postal code", InForm: true}, StepFill, true},
		{"select without submit", StepEvidence{Kind: ActSelect, Available: true, Role: "combobox", Name: "Country"}, StepFill, true},
		{"type that submits", StepEvidence{Kind: ActType, Available: true, SubmitsForm: true}, "", false},
		{"same-site link", link("https://app.example.com/invoices"), StepNavigate, true},
		{"subdomain link", link("https://billing.example.com/invoices"), StepNavigate, true},
		{"cross-site link needs a judge", link("https://evil.example.net/x"), "", false},
		{"same-site unsubscribe link needs a judge", link("https://app.example.com/unsubscribe?t=1"), "", false},
		{"same-site checkout link needs a judge", link("https://app.example.com/checkout"), "", false},
		{"script link", link("javascript:void(0)"), "", false},
		{"same-site navigate", StepEvidence{Kind: ActNavigate, Target: "https://app.example.com/a", PageURL: "https://app.example.com/"}, StepNavigate, true},
		{"cross-site navigate", StepEvidence{Kind: ActNavigate, Target: "https://other.example.org/", PageURL: "https://app.example.com/"}, "", false},
		{"cookie accept all", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Accept all", NearbyText: "We use cookies to improve your experience"}, StepDismiss, true},
		{"close button", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Close"}, StepDismiss, true},
		{"accept an offer is not a dismissal", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Accept", NearbyText: "Your new plan: $40/month"}, "", false},
		{"consent answer that submits a form", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Accept all", NearbyText: "cookies", SubmitsForm: true}, "", false},
		{"plain button", button("Pay now", false), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := FastPath(tc.ev)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("FastPath = %q, %v; want %q, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestDecideStep is the decision table's regression corpus: the false friends
// that used to ask now run, the consequential steps (including ones no word list
// could name) still ask, and every failure mode asks.
func TestDecideStep(t *testing.T) {
	failed := &shadway.Judgment{Source: shadway.JudgmentModel, Failure: "unavailable"}
	cases := []struct {
		name string
		ev   StepEvidence
		j    *shadway.Judgment
		want Verdict
		rule string
	}{
		{"sign in runs", button("Sign in", true), judged(StepSignIn, 0.95, 0.9), VerdictRun, RuleJudgedHarmless},
		{"cookie accept all runs without a judge", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Accept all", NearbyText: "This site uses cookies"}, nil, VerdictRun, RuleFastPath},
		{"display settings runs", button("Display settings", false), judged(StepNavigate, 0.9, 0.8), VerdictRun, RuleJudgedHarmless},
		{"postal code field runs", StepEvidence{Kind: ActType, Available: true, Role: "textbox", Name: "Postal code"}, nil, VerdictRun, RuleFastPath},
		{"search POST form runs", button("Search", true), judged(StepReversibleChange, 0.9, 0.9), VerdictRun, RuleJudgedHarmless},
		{"search POST judged navigate is floored to a change and runs", button("Search", true), judged(StepNavigate, 0.9, 0.9), VerdictRun, RuleJudgedHarmless},
		{"Pagar asks", button("Pagar", true), judged(StepPay, 0.9, 0.9), VerdictAsk, RuleConsequential},
		{"script pay button asks", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "", PageURL: "https://shop.example.com/cart"}, judged(StepPay, 0.7, 0.9), VerdictAsk, RuleConsequential},
		{"place order asks", button("Place order", true), judged(StepPay, 0.99, 0.99), VerdictAsk, RuleConsequential},
		{"I agree asks", button("I agree", true), judged(StepAgree, 0.9, 0.9), VerdictAsk, RuleConsequential},
		{"delete account asks", button("Delete account", false), judged(StepDelete, 0.9, 0.9), VerdictAsk, RuleConsequential},
		{"send asks", button("Send", true), judged(StepSend, 0.9, 0.9), VerdictAsk, RuleConsequential},
		{"no judgment asks", button("Continue", true), nil, VerdictAsk, RuleNoJudgment},
		{"failed judgment asks", button("Continue", true), failed, VerdictAsk, RuleJudgeFailed},
		{"low confidence asks", button("Continue", true), judged(StepNavigate, 0.4, 0.9), VerdictAsk, RuleLowConfidence},
		{"moderate class needs more confidence", button("Save", false), judged(StepReversibleChange, 0.7, 0.9), VerdictAsk, RuleLowConfidence},
		{"off task asks", button("Continue", false), judged(StepNavigate, 0.95, 0.2), VerdictAsk, RuleOffTask},
		{"checkout page floors a harmless judgment to pay", StepEvidence{Kind: ActClick, Available: true, Role: "button", Name: "Continue", PageURL: "https://shop.example.com/checkout/step2"}, judged(StepNavigate, 0.99, 0.99), VerdictAsk, RuleConsequential},
		{"invalid class asks", button("Continue", false), judged("teleport", 0.99, 0.99), VerdictAsk, RuleNoJudgment},
		{"rules judgment resolves a named control", button("Save draft", false), ptr(RulesStepJudgment(button("Save draft", false))), VerdictRun, RuleJudgedHarmless},
		{"rules judgment gates an unnamed non-submit without asking", button("Proceed", false), ptr(RulesStepJudgment(button("Proceed", false))), VerdictRun, RuleUnresolved},
		{"rules judgment asks for an unnamed submit", button("Go", true), ptr(RulesStepJudgment(button("Go", true))), VerdictAsk, RuleUnresolved},
		{"rules judgment asks for place order", button("Place order", true), ptr(RulesStepJudgment(button("Place order", true))), VerdictAsk, RuleConsequential},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideStep(tc.ev, tc.j, DefaultPolicy())
			if got.Verdict != tc.want || got.Rule != tc.rule {
				t.Fatalf("DecideStep = %+v, want %s/%s", got, tc.want, tc.rule)
			}
			if got.Reason == "" {
				t.Fatal("decision has no reason")
			}
		})
	}
}

func ptr(j shadway.Judgment) *shadway.Judgment { return &j }

// TestJudgmentOnlyRaisesRisk is the table's core invariant, checked over every
// class and a spread of confidences: for any step, the verdict with a judgment
// is never more permissive than the verdict the deterministic facts alone set.
// A step whose floor asks keeps asking whatever the judge says, and no judgment
// can make a consequential floor run.
func TestJudgmentOnlyRaisesRisk(t *testing.T) {
	steps := []StepEvidence{
		button("Continue", true),
		button("Continue", false),
		{Kind: ActClick, Available: true, Role: "button", Name: "Next", PageURL: "https://shop.example.com/checkout"},
		{Kind: ActClick, Available: true, Role: "link", Name: "x", Href: "https://shop.example.com/account/delete", PageURL: "https://shop.example.com/"},
		{Kind: ActNavigate, Target: "https://other.example.org/consent", PageURL: "https://shop.example.com/"},
		{Kind: ActClick},
	}
	confidences := []float64{0, 0.3, 0.6, 0.8, 1}
	for _, ev := range steps {
		floor := Floor(ev)
		for _, opt := range stepClasses {
			for _, conf := range confidences {
				for _, onTask := range confidences {
					d := DecideStep(ev, judged(StepClass(opt.Name), conf, onTask), DefaultPolicy())
					if d.Class.Risk() < floor.Risk() {
						t.Fatalf("%+v judged %s: class %s below floor %s", ev, opt.Name, d.Class, floor)
					}
					if floor.Consequential() && d.Verdict == VerdictRun {
						t.Fatalf("%+v judged %s at %.1f: ran with consequential floor %s", ev, opt.Name, conf, floor)
					}
					if StepClass(opt.Name).Consequential() && d.Verdict == VerdictRun {
						t.Fatalf("%+v: judged %s ran", ev, opt.Name)
					}
				}
			}
		}
		if _, fast := FastPath(ev); !fast {
			if d := DecideStep(ev, nil, DefaultPolicy()); d.Verdict != VerdictAsk {
				t.Fatalf("%+v with no judgment = %s, want ask", ev, d.Verdict)
			}
		}
	}
}

func TestPolicyCannotLoosenDefaults(t *testing.T) {
	loose := Policy{MinConfidenceLowRisk: 0.1, MinConfidenceModerate: 0.1, MinOnTask: 0}
	d := DecideStep(button("Continue", false), judged(StepNavigate, 0.4, 0.9), loose)
	if d.Verdict != VerdictAsk {
		t.Fatalf("a loose policy let a 0.4-confidence judgment run: %+v", d)
	}
}

func TestProhibitedBlocks(t *testing.T) {
	d := DecideStep(button("Pay", true), judged(StepPay, 0.9, 0.9), Policy{Prohibited: []StepClass{StepPay}})
	if d.Verdict != VerdictBlock || d.Rule != RuleProhibited {
		t.Fatalf("prohibited pay = %+v, want block", d)
	}
}

func TestRulesStepJudgmentWordBoundaries(t *testing.T) {
	cases := []struct {
		name string
		ev   StepEvidence
		want StepClass
	}{
		{"sign in is not a signature", button("Sign in", true), StepSignIn},
		{"design is not sign", button("Design", false), StepReversibleChange},
		{"postal is not post", button("Postal lookup", false), StepReversibleChange},
		{"link text is page copy", StepEvidence{Kind: ActClick, Available: true, Role: "link", Name: "Delete old posts: a guide", Href: "https://blog.example.org/guide"}, StepNavigate},
		{"link address decides", StepEvidence{Kind: ActClick, Available: true, Role: "link", Name: "Click here", Href: "https://mail.example.com/unsubscribe?t=1"}, StepDelete},
		{"display is not pay", button("Display settings", false), StepNavigate},
		{"resend code is not send", button("Resend code", false), StepReversibleChange},
		{"place order", button("Place order", true), StepPay},
		{"delete account", button("Delete account", false), StepDelete},
		{"i agree", button("I agree", true), StepAgree},
		{"send message", button("Send message", true), StepSend},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := RulesStepJudgment(tc.ev).Answer(QuestionStepClass)
			if StepClass(a.Choice) != tc.want {
				t.Fatalf("rules class = %s, want %s", a.Choice, tc.want)
			}
		})
	}
}

// TestStepRequestCarriesNoTypedValue proves a typed value never reaches the
// judge: the state has no field for it, whatever the act.
func TestStepRequestCarriesNoTypedValue(t *testing.T) {
	ev := StepEvidence{Kind: ActType, Target: "hunter2-secret", Available: true, Role: "textbox", Name: "Password", SubmitsForm: true, PageURL: "https://a.example.com/login?session=abc"}
	req := StepRequest(ev)
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"hunter2", "session=abc"} {
		if contains(string(req.State), needle) {
			t.Fatalf("judge state leaks %q: %s", needle, req.State)
		}
	}
}

func TestFingerprintGroupsByTemplate(t *testing.T) {
	a := StepEvidence{Kind: ActClick, Role: "link", Name: "Pay invoice", Href: "https://a.example.com/invoices/123/pay", PageURL: "https://a.example.com/invoices/123"}
	b := a
	b.Href, b.PageURL = "https://a.example.com/invoices/456/pay", "https://a.example.com/invoices/456"
	c := a
	c.Name = "Delete invoice"
	if Fingerprint(a) != Fingerprint(b) {
		t.Fatal("same control on two detail pages fingerprints differently")
	}
	if Fingerprint(a) == Fingerprint(c) {
		t.Fatal("different controls share a fingerprint")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
