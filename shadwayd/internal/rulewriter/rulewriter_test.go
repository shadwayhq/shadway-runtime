package rulewriter

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// script replies with its tool calls in order.
type script struct {
	replies []modeldriver.ToolCall
	sent    []modeldriver.Request
}

func (s *script) Plan(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	s.sent = append(s.sent, req)
	if len(s.sent) > len(s.replies) {
		return modeldriver.Completion{}, nil
	}
	return modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{s.replies[len(s.sent)-1]}}, nil
}

func call(name, input string) modeldriver.ToolCall {
	return modeldriver.ToolCall{ID: "c", Name: name, Input: []byte(input)}
}

var acme = Workspace{
	Name: "Acme", Currency: "gbp", TimeZone: "Europe/London",
	People: []Named{{ID: "usr_sam", Name: "Sam Ortiz"}},
	Teams:  []Named{{ID: "wrl_legal", Name: "Legal"}},
}

func writer(t *testing.T, s *script) *Writer {
	t.Helper()
	models := modeldriver.NewRegistry()
	models.Register("scripted", s)
	w, err := New(models, "scripted/m")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWriteTurnsASentenceIntoARule(t *testing.T) {
	s := &script{replies: []modeldriver.ToolCall{
		// The first try names a team the workspace doesn't have; the writer
		// sends it back.
		call(toolRule, `{"outcome":"ask","activities":["agree"],"answerer":{"kind":"team","ref":"wrl_finance"}}`),
		call(toolRule, `{"outcome":"ask","activities":["agree"],"answerer":{"kind":"team","ref":"wrl_legal"},"backup":{"kind":"person","ref":"usr_sam"},"note":"Sam answers if Legal hasn't in time."}`),
	}}
	d, err := writer(t, s).Write(context.Background(), "Ask Legal before signing anything, and Sam if they don't answer", acme)
	if err != nil {
		t.Fatal(err)
	}
	want := rules.Rule{
		Outcome: rules.Ask, Activities: []rules.Activity{rules.Agree},
		Answerer: &rules.Answerer{Kind: rules.AnswererTeam, Ref: "wrl_legal"},
		Backup:   &rules.Answerer{Kind: rules.AnswererPerson, Ref: "usr_sam"},
	}
	if d.Rule.Outcome != want.Outcome || *d.Rule.Answerer != *want.Answerer || *d.Rule.Backup != *want.Backup || d.Note == "" {
		t.Fatalf("draft = %+v", d)
	}
	if len(s.sent) != 2 || !strings.Contains(s.sent[1].Messages[len(s.sent[1].Messages)-1].Content, `No team has id "wrl_finance"`) {
		t.Fatalf("the model was not told about the unknown team: %+v", s.sent)
	}
}

func TestWriteRefusesWhatRulesCannotCheck(t *testing.T) {
	s := &script{replies: []modeldriver.ToolCall{
		call(toolCannot, `{"reason":"Shadway can't tell what a message says. Try a rule about who it goes to."}`),
	}}
	_, err := writer(t, s).Write(context.Background(), "Ask before sending anything rude", acme)
	var cannot *CannotError
	if !errors.As(err, &cannot) || !strings.Contains(cannot.Reason, "can't tell what a message says") {
		t.Fatalf("err = %v", err)
	}
}

func TestWriteSendsBackARuleTheGuardCannotEnforce(t *testing.T) {
	s := &script{replies: []modeldriver.ToolCall{
		call(toolRule, `{"outcome":"never","activities":["call"],"instead":"wait"}`),
		call(toolRule, `{"outcome":"never","activities":["call"],"instead":"wait","conditions":{"outside_hours":{"of":"now","start_minute":480,"end_minute":1200}}}`),
	}}
	d, err := writer(t, s).Write(context.Background(), "Never call anyone at night their time", acme)
	if err != nil {
		t.Fatal(err)
	}
	if d.Rule.Conditions.Outside == nil || d.Rule.Instead != rules.InsteadWait {
		t.Fatalf("draft = %+v", d.Rule)
	}
	if !strings.Contains(s.sent[1].Messages[len(s.sent[1].Messages)-1].Content, "time of day") {
		t.Fatal("the validator's reason was not sent back")
	}
}
