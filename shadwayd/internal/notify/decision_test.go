package notify

import (
	"os"
	"strings"
	"testing"
)

func sampleDecision() DecisionContent {
	return DecisionContent{
		Workspace: "Acme", JobTitle: "Schedule final interviews", MandateID: "mnd_1",
		Headline: "Priya Raman can only do Oct 20. Book it?",
		Why:      "That’s 3 days after your deadline of Oct 17. Maya and Sam are both free that morning. The other 5 candidates are booked or close to it.",
		Choices: []DecisionChoice{
			{ID: "1", Label: "Offer her a remote interview on Thursday", Detail: "Stays inside your deadline", Suggested: true},
			{ID: "2", Label: "Book Oct 20", Detail: "Maya and Sam are free that morning", Warning: "3 days after your deadline"},
		},
		OtherAllowed: true, Next: "Shadway calls Priya right after to confirm.",
		Token: "dl_abc", Owner: true,
	}
}

func TestRenderDecisionLinksEachChoiceThroughTheConfirmPage(t *testing.T) {
	m := RenderDecision("https://app.example.com", sampleDecision())
	if m.Subject != "Priya Raman can only do Oct 20. Book it?" {
		t.Fatalf("subject = %q", m.Subject)
	}
	for _, want := range []string{
		"https://app.example.com/answer#c=1&amp;t=dl_abc",
		"https://app.example.com/answer#c=2&amp;t=dl_abc",
		"Suggested", "Schedule final interviews", "Open the job",
		"You started “Schedule final interviews” in Acme.", "3 days after your deadline",
	} {
		if !strings.Contains(m.HTML, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if !strings.Contains(m.Text, "1. Offer her a remote interview on Thursday (suggested)") {
		t.Errorf("text = %s", m.Text)
	}
	if os.Getenv("WRITE_DECISION_EMAIL") != "" {
		_ = os.WriteFile(os.Getenv("WRITE_DECISION_EMAIL"), []byte(m.HTML), 0o600)
	}
}

func TestRenderDecisionEscapes(t *testing.T) {
	c := sampleDecision()
	c.Headline = `<script>alert(1)</script>`
	c.Choices[0].Label = `"><img src=x>`
	m := RenderDecision("https://app.example.com", c)
	if strings.Contains(m.HTML, "<script>alert") || strings.Contains(m.HTML, "<img src=x>") {
		t.Fatal("unescaped model text in the email")
	}
}

func TestRenderOutsideSaysWhoAsksAndThatItIsAnAI(t *testing.T) {
	m := RenderOutside("https://app.example.com", OutsideContent{
		Workspace: "Acme", Starter: "Jordan Kim", RecipientName: "Greta Lind",
		Headline: "Can you confirm 20 laptops arrive by Oct 17?",
		Why:      "Acme’s order PO-4471 for 20 laptops needs to reach our Austin office by Friday, Oct 17, when new hires start.",
		Choices:  []DecisionChoice{{ID: "1", Label: "Yes, by Oct 17"}, {ID: "2", Label: "No, it will be later", Detail: "Pick the date on the next page"}},
		Token:    "dl_x", Replies: true, OtherAllowed: true,
	})
	for _, want := range []string{
		"Hi Greta,", "I’m Shadway, an AI assistant working for Jordan Kim at Acme.",
		"https://app.example.com/answer#c=2&amp;t=dl_x", "reply to this email", "Jordan Kim sees your answer either way.",
		"Acme is responsible for this request", "shadway.com",
	} {
		if !strings.Contains(m.HTML, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if os.Getenv("WRITE_OUTSIDE_EMAIL") != "" {
		_ = os.WriteFile(os.Getenv("WRITE_OUTSIDE_EMAIL"), []byte(m.HTML), 0o600)
	}
}

func TestOutsideFromName(t *testing.T) {
	if got := outsideFromName("Jordan Kim", "Acme"); got != "Jordan Kim via Shadway" {
		t.Fatal(got)
	}
	if got := withDisplayName("Shadway <notifications@shadway.com>", `Jordan "Evil" <x@y>`); got != `"Jordan Evil x@y" <notifications@shadway.com>` {
		t.Fatalf("got %s", got)
	}
}
