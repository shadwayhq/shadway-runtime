package shadway_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func validAsk() shadway.Ask {
	return shadway.Ask{
		Headline: "  Priya can only do Oct 20. Book it? ",
		Why:      "That's 3 days after your deadline.",
		Facts:    []shadway.AskFact{{Label: "Deadline", Value: "Fri Oct 17"}},
		Choices: []shadway.AskChoice{
			{ID: "remote", Label: "Offer a remote interview Thursday", Suggested: true},
			{ID: "late", Label: "Book Oct 20", Warning: "3 days after your deadline"},
		},
		Next: "Shadway calls Priya right after.",
	}.Normalize()
}

func TestAskNormalizeNumbersChoices(t *testing.T) {
	q := validAsk()
	if q.Headline != "Priya can only do Oct 20. Book it?" {
		t.Fatalf("headline not trimmed: %q", q.Headline)
	}
	if q.Choices[0].ID != "1" || q.Choices[1].ID != "2" {
		t.Fatalf("ids = %q, %q; want 1, 2", q.Choices[0].ID, q.Choices[1].ID)
	}
	if err := q.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestAskValidate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*shadway.Ask)
	}{
		{name: "no headline", mutate: func(q *shadway.Ask) { q.Headline = "" }},
		{name: "long headline", mutate: func(q *shadway.Ask) { q.Headline = strings.Repeat("a", shadway.MaxAskHeadline+1) }},
		{name: "one choice", mutate: func(q *shadway.Ask) { q.Choices = q.Choices[:1] }},
		{name: "five choices", mutate: func(q *shadway.Ask) {
			for len(q.Choices) < 5 {
				q.Choices = append(q.Choices, shadway.AskChoice{Label: "x" + strings.Repeat("y", len(q.Choices))})
			}
			*q = q.Normalize()
		}},
		{name: "two suggested", mutate: func(q *shadway.Ask) { q.Choices[1].Suggested = true }},
		{name: "duplicate labels", mutate: func(q *shadway.Ask) { q.Choices[1].Label = "offer a remote interview thursday" }},
		{name: "unnumbered", mutate: func(q *shadway.Ask) { q.Choices[0].ID = "a" }},
		{name: "empty fact", mutate: func(q *shadway.Ask) { q.Facts[0].Value = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := validAsk()
			q.Choices = append([]shadway.AskChoice(nil), q.Choices...)
			q.Facts = append([]shadway.AskFact(nil), q.Facts...)
			tc.mutate(&q)
			if err := q.Validate(); !errors.Is(err, shadway.ErrInvalidAsk) {
				t.Fatalf("err = %v, want ErrInvalidAsk", err)
			}
		})
	}
}

func TestAskValidateAnswer(t *testing.T) {
	q := validAsk()
	closed := q
	closed.NoOther = true
	cases := []struct {
		name    string
		q       shadway.Ask
		answer  shadway.AskAnswer
		wantErr bool
	}{
		{name: "choice", q: q, answer: shadway.AskAnswer{ChoiceID: "2", Channel: "app"}},
		{name: "own words", q: q, answer: shadway.AskAnswer{Text: "Ask her about Wednesday", Channel: "email"}},
		{name: "choice with note", q: q, answer: shadway.AskAnswer{ChoiceID: "1", Note: "keep it short", Channel: "link"}},
		{name: "unknown choice", q: q, answer: shadway.AskAnswer{ChoiceID: "3", Channel: "app"}, wantErr: true},
		{name: "both", q: q, answer: shadway.AskAnswer{ChoiceID: "1", Text: "and also", Channel: "app"}, wantErr: true},
		{name: "neither", q: q, answer: shadway.AskAnswer{Channel: "app"}, wantErr: true},
		{name: "own words not allowed", q: closed, answer: shadway.AskAnswer{Text: "something", Channel: "app"}, wantErr: true},
		{name: "unknown channel", q: q, answer: shadway.AskAnswer{ChoiceID: "1", Channel: "fax"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.q.ValidateAnswer(tc.answer)
			if tc.wantErr != (err != nil) {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && !errors.Is(err, shadway.ErrInvalidAnswer) {
				t.Fatalf("err = %v, want ErrInvalidAnswer", err)
			}
		})
	}
}
