package replies

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func question(noOther bool) shadway.Ask {
	return shadway.Ask{
		Headline: "Book Oct 20?",
		Choices: []shadway.AskChoice{
			{ID: "1", Label: "Offer a remote interview on Thursday"},
			{ID: "2", Label: "Book Oct 20"},
		},
		NoOther: noOther,
	}
}

func TestParse(t *testing.T) {
	gmail := "2\n\nOn Tue, Oct 14, 2026 at 9:41 AM Shadway <notifications@shadway.com> wrote:\n> Priya Raman can only do Oct 20. Book it?\n> 1. Offer"
	cases := []struct {
		name       string
		text       string
		noOther    bool
		wantChoice string
		wantNote   string
		wantText   string
		wantOK     bool
	}{
		{name: "number", text: "1", wantChoice: "1", wantOK: true},
		{name: "number with period", text: "2.", wantChoice: "2", wantOK: true},
		{name: "number in parentheses", text: "(1)", wantChoice: "1", wantOK: true},
		{name: "number and a note", text: "2 - but ask Maya first", wantChoice: "2", wantNote: "but ask Maya first", wantOK: true},
		{name: "gmail quote is ignored", text: gmail, wantChoice: "2", wantOK: true},
		{name: "outlook quote is ignored", text: "1\r\n\r\n________________________________\r\nFrom: Shadway\r\n2", wantChoice: "1", wantOK: true},
		{name: "label", text: "book oct 20!", wantChoice: "2", wantOK: true},
		{name: "own words", text: "Ask her about Oct 15 instead.\nThanks", wantText: "Ask her about Oct 15 instead.\nThanks", wantOK: true},
		{name: "a number that is no choice is words", text: "3 options would be better", wantText: "3 options would be better", wantOK: true},
		{name: "own words not taken", text: "Ask her about Oct 15", noOther: true},
		{name: "empty", text: "\n\n> quoted only"},
		{name: "signature only", text: "--\nAlex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := Parse(tc.text, question(tc.noOther))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.wantOK, got)
			}
			if got.ChoiceID != tc.wantChoice || got.Note != tc.wantNote || got.Text != tc.wantText {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
