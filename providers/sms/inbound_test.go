package sms

import (
	"context"
	"fmt"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

type optedOutClient struct{}

func (optedOutClient) Send(context.Context, shadway.Credentials, SendRequest) (Message, error) {
	return Message{}, fmt.Errorf("vendor refused: %w", ErrRecipientOptedOut)
}

func (optedOutClient) GetMessage(context.Context, shadway.Credentials, string) (Message, error) {
	return Message{}, nil
}

func TestOptOutIsDefinitiveRefusal(t *testing.T) {
	p, err := New(optedOutClient{})
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Execute(context.Background(), shadway.Execution{
		IdempotencyKey: "k", Action: shadway.Action{Name: ActionSend, Params: map[string]any{"to": "+14155552671", "body": "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Err != "sms_recipient_opted_out" || result.Indeterminate {
		t.Errorf("result = %+v, want a definitive opt-out", result)
	}
}

func TestClassifyKeyword(t *testing.T) {
	cases := map[string]Keyword{
		"STOP": KeywordStop, " stop all ": KeywordStop, "Unsubscribe": KeywordStop,
		"START": KeywordStart, "help": KeywordHelp,
		"stop it": KeywordNone, "": KeywordNone, "Tuesday works": KeywordNone,
	}
	for body, want := range cases {
		if got := ClassifyKeyword(body); got != want {
			t.Errorf("ClassifyKeyword(%q) = %q, want %q", body, got, want)
		}
	}
}
