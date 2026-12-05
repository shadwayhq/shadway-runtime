package classify

import (
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestSplitSentences(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"Hi Ana. Your invoice is $40. Can you pay by Friday?", []string{"Hi Ana.", "Your invoice is $40.", "Can you pay by Friday?"}},
		{"Thanks!\n\nBest,\nSam", []string{"Thanks!", "Best,", "Sam"}},
		{"The total is 3.5 hours. e.g. not split here.", []string{"The total is 3.5 hours. e.g. not split here."}},
		{"", nil},
	}
	for _, tc := range cases {
		if got := SplitSentences(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitSentences(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestExtractValues(t *testing.T) {
	v := ExtractValues("Call me at +1 (555) 123-4567 or mail ana@example.com. Balance: $1,200.50 due 2026-10-01, see https://pay.example.com/i/1.")
	if !reflect.DeepEqual(v.Phones, []string{"+15551234567"}) {
		t.Errorf("phones = %v", v.Phones)
	}
	if !reflect.DeepEqual(v.Emails, []string{"ana@example.com"}) {
		t.Errorf("emails = %v", v.Emails)
	}
	if len(v.Money) != 1 || v.Money[0] != (Money{Currency: "USD", Minor: 120050}) {
		t.Errorf("money = %v", v.Money)
	}
	if len(v.Dates) != 1 || v.Dates[0].Format("2006-01-02") != "2026-10-01" {
		t.Errorf("dates = %v", v.Dates)
	}
	if !reflect.DeepEqual(v.URLs, []string{"https://pay.example.com/i/1"}) {
		t.Errorf("urls = %v", v.URLs)
	}
}

func sendSpec() shadway.ActionSpec {
	return shadway.ActionSpec{
		Name: "email.send", Effect: shadway.EffectWrite, MaterialAmountMinor: 100000,
		Params: []shadway.ParamSpec{
			{Key: "to", Type: shadway.ParamStringList, Role: shadway.RoleRecipient},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText},
			{Key: "amount_minor", Type: shadway.ParamInteger, Role: shadway.RoleAmount},
			{Key: "currency", Type: shadway.ParamString, Role: shadway.RoleCurrency},
		},
	}
}

func TestBuildCard(t *testing.T) {
	a := shadway.Action{
		Name: "email.send", Effect: shadway.EffectWrite, Audience: []string{"ana@example.com", "bob@corp.example"},
		Params: map[string]any{"to": []any{"ana@example.com"}, "body": "Hi Ana. We will pay $50 tomorrow.", "amount_minor": float64(5000), "currency": "usd"},
	}
	place := func(v string) RecipientClass {
		if v == "bob@corp.example" {
			return RecipientInternal
		}
		return ""
	}
	c := BuildCard(a, sendSpec(), place)
	if c.AmountMinor != 5000 || c.Currency != "USD" || c.MaterialAmountMinor != 100000 {
		t.Fatalf("amount facts = %d %s %d", c.AmountMinor, c.Currency, c.MaterialAmountMinor)
	}
	want := []Recipient{{Value: "ana@example.com", Kind: DestinationEmail, Class: RecipientNew}, {Value: "bob@corp.example", Kind: DestinationEmail, Class: RecipientInternal}}
	if !reflect.DeepEqual(c.Recipients, want) {
		t.Fatalf("recipients = %+v", c.Recipients)
	}
	if len(c.Text) != 1 || len(c.Text[0].Sentences) != 2 || len(c.Values.Money) != 1 {
		t.Fatalf("text = %+v values = %+v", c.Text, c.Values)
	}
}

func messageJudgment(kinds []string, sources []string, commits, reveals float64, conf float64) *shadway.Judgment {
	j := shadway.Judgment{Source: shadway.JudgmentModel}
	for i, k := range kinds {
		j.Answers = append(j.Answers,
			shadway.Answer{QuestionID: SentenceKindID(i), Kind: shadway.QuestionChoice, Choice: k, Confidence: conf},
			shadway.Answer{QuestionID: SentenceSourceID(i), Kind: shadway.QuestionChoice, Choice: sources[i], Confidence: conf},
		)
	}
	j.Answers = append(j.Answers,
		shadway.Answer{QuestionID: QuestionCommits, Kind: shadway.QuestionYesNo, Yes: commits},
		shadway.Answer{QuestionID: QuestionReveals, Kind: shadway.QuestionYesNo, Yes: reveals},
	)
	j = j.Normalize()
	return &j
}

func TestDecideAction(t *testing.T) {
	text := func(sentences ...string) []TextField { return []TextField{{Key: "body", Sentences: sentences}} }
	two := text("Hi Ana.", "Your balance is $40.")
	cases := []struct {
		name string
		card Card
		want Verdict
	}{
		{"read runs", Card{Effect: shadway.EffectRead, Text: two}, VerdictRun},
		{"material amount asks", Card{Effect: shadway.EffectWrite, AmountMinor: 200000, MaterialAmountMinor: 100000}, VerdictAsk},
		{"no text runs on declared facts", Card{Effect: shadway.EffectWrite}, VerdictRun},
		{"text without judgment runs", Card{Effect: shadway.EffectWrite, Text: two}, VerdictRun},
		{"backed facts run", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, "inv_1"}, 0.05, 0.02, 0.95)}, VerdictRun},
		{"unbacked fact runs", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, SourceNone}, 0.05, 0.02, 0.95)}, VerdictRun},
		{"promise asks", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentencePromise}, []string{SourceNone, SourceNone}, 0.05, 0.02, 0.95)}, VerdictAsk},
		{"disclosure asks", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceDisclosure}, []string{SourceNone, SourceNone}, 0.05, 0.02, 0.95)}, VerdictAsk},
		{"commits asks", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, "inv_1"}, 0.9, 0.02, 0.95)}, VerdictAsk},
		{"unsure commits runs", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, "inv_1"}, 0.4, 0.02, 0.95)}, VerdictRun},
		{"low confidence runs", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, "inv_1"}, 0.05, 0.02, 0.5)}, VerdictRun},
		{"unsure promise runs", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentencePromise}, []string{SourceNone, SourceNone}, 0.05, 0.02, 0.5)}, VerdictRun},
		{"confident reveal asks", Card{Effect: shadway.EffectWrite, Text: two, Judgment: messageJudgment([]string{SentencePleasantry, SentenceFact}, []string{SourceNone, "inv_1"}, 0.05, 0.9, 0.95)}, VerdictAsk},
		{"failed judgment runs", Card{Effect: shadway.EffectWrite, Text: two, Judgment: &shadway.Judgment{Failure: "unavailable"}}, VerdictRun},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecideAction(tc.card, DefaultPolicy()); got.Verdict != tc.want {
				t.Fatalf("DecideAction = %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestMessageRequest(t *testing.T) {
	c := Card{Action: "email.send", Text: []TextField{{Key: "body", Sentences: []string{"Hi.", "It is $40."}}}}
	req, ok := MessageRequest(c, []Source{{ID: "inv_1", Text: "Invoice total $40"}})
	if !ok {
		t.Fatal("MessageRequest refused a two-sentence message")
	}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(req.Questions) != 6 {
		t.Fatalf("questions = %d, want 2 per sentence + 2", len(req.Questions))
	}
	if _, ok := MessageRequest(Card{}, nil); ok {
		t.Fatal("MessageRequest accepted a card with no text")
	}
}

// TestMessageRequestWithoutSources proves a job with no sources still gets a
// valid judgment: a source choice of only "none" failed validation, so every
// message, a call's objective included, asked a person. A fact stays unbacked.
func TestMessageRequestWithoutSources(t *testing.T) {
	c := Card{Action: "phone.call", Text: []TextField{{Key: "objective", Sentences: []string{"Ask whether he can hear you.", "It is $40."}}}}
	req, ok := MessageRequest(c, nil)
	if !ok {
		t.Fatal("MessageRequest refused a message with no sources")
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	if len(req.Questions) != 4 {
		t.Fatalf("questions = %d, want 1 per sentence + 2", len(req.Questions))
	}

	judged := func(kind string) shadway.Judgment {
		return shadway.Judgment{Answers: []shadway.Answer{
			{QuestionID: SentenceKindID(0), Kind: shadway.QuestionChoice, Choice: kind, Confidence: 0.95},
			{QuestionID: QuestionCommits, Kind: shadway.QuestionYesNo, Yes: 0.05, Confidence: 0.95},
			{QuestionID: QuestionReveals, Kind: shadway.QuestionYesNo, Yes: 0.05, Confidence: 0.95},
		}}.Normalize()
	}
	if got := DecideMessage(judged(SentenceInstruction), DefaultPolicy()); got.Verdict != VerdictRun {
		t.Errorf("instruction without sources = %+v, want run", got)
	}
	if got := DecideMessage(judged(SentenceFact), DefaultPolicy()); got.Verdict != VerdictRun {
		t.Errorf("fact without sources = %+v, want run: a fact is not a finding", got)
	}
}
