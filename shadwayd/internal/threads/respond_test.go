package threads

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

var testCatalog = []Capability{
	{Name: "email.send", Description: "Send an email", Status: "active", ExecutionMode: "available"},
	{Name: "phone.call", Description: "Phone calls", Status: "active", ExecutionMode: "unavailable"},
	{Name: "legal.file", Status: "active", ExecutionMode: "available", Recipe: true},
}

func TestValidateTurn(t *testing.T) {
	running := TurnInput{Job: json.RawMessage(`{"id":"mnd_1"}`), Capabilities: testCatalog}
	idle := TurnInput{Capabilities: testCatalog, Apps: []ConnectedApp{{ID: "gmail", Name: "Gmail"}}}
	asking := running
	asking.Questions = []OpenQuestion{
		{ID: "apr_1", Text: "Priya can only do Oct 20. Book it?", Other: true, Choices: []OpenChoice{{ID: "c1", Label: "Offer Thursday"}, {ID: "c2", Label: "Book Oct 20"}}},
		{ID: "apr_2", Text: "Send from talent@?", Choices: []OpenChoice{{ID: "c1", Label: "Yes"}, {ID: "c2", Label: "No"}}},
	}
	job := invoiceJob()
	question := &QuestionSpec{Text: "Which inbox?", Choices: []ChoiceSpec{{Label: "talent@", Suggested: true}, {Label: "you@"}}}
	cases := []struct {
		name    string
		turn    Turn
		in      TurnInput
		wantErr error
	}{
		{name: "plain reply", turn: Turn{Action: actionReply, Reply: "Hi! What can I do?"}, in: idle},
		{name: "reply that promises work", turn: Turn{Action: actionReply, Reply: "I'll send each person a follow-up."}, in: idle, wantErr: errPromise},
		{name: "reply that says what it can do", turn: Turn{Action: actionReply, Reply: "I can follow up by email."}, in: idle},
		{name: "reply that offers", turn: Turn{Action: actionReply, Reply: "Tell me what you need done and I'll send the emails for you. What's on your plate?"}, in: idle},
		{name: "reply that offers to take over", turn: Turn{Action: actionReply, Reply: "I'm Shadway. Tell me what you want done and I'll take it from there."}, in: idle},
		{name: "reply that promises after a full stop", turn: Turn{Action: actionReply, Reply: "Tell me more later. I'll send the follow-ups now."}, in: idle, wantErr: errPromise},
		{name: "start", turn: Turn{Action: actionStart, Reply: "Here's the plan.", Job: &job}, in: idle},
		{name: "start while a job runs", turn: Turn{Action: actionStart, Reply: "Here's the plan.", Job: &job}, in: running, wantErr: ErrInvalidReply},
		{name: "start without a job", turn: Turn{Action: actionStart, Reply: "Here's the plan."}, in: idle, wantErr: ErrInvalidReply},
		{name: "start with an unknown capability", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Capabilities: []string{"browser"}}}, in: idle, wantErr: ErrInvalidCapability},
		{name: "start choosing an action", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Capabilities: []string{"legal.file"}}}, in: idle, wantErr: ErrInvalidCapability},
		{name: "start naming what's unavailable", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Unavailable: []string{"phone.call"}}}, in: idle},
		{name: "unavailable that is available", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Unavailable: []string{"email.send"}}}, in: idle, wantErr: ErrInvalidReply},
		{name: "unavailable in plain words", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Unavailable: []string{"phone calls"}}}, in: idle},
		{name: "apps without kinds of change", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Apps: []string{"gmail"}}}, in: idle, wantErr: ErrInvalidReply},
		{name: "an app that isn't connected", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Apps: []string{"outlook"}, Effects: []string{"send"}}}, in: idle, wantErr: ErrInvalidReply},
		{name: "a due that isn't a date", turn: Turn{Action: actionStart, Reply: "Plan.", Job: &JobSpec{Title: "T", Objective: "O", Steps: []string{"s"}, DoneWhen: "d", Due: "Friday"}}, in: idle, wantErr: ErrInvalidReply},
		{name: "two suggested choices", turn: Turn{Action: actionAsk, Reply: "One question.", Question: &QuestionSpec{Text: "Which?", Choices: []ChoiceSpec{{Label: "a", Suggested: true}, {Label: "b", Suggested: true}}}}, in: idle, wantErr: ErrInvalidReply},
		{name: "ask", turn: Turn{Action: actionAsk, Reply: "One question first.", Question: question}, in: idle},
		{name: "steer", turn: Turn{Action: actionSteer, Reply: "Paused.", Changes: []ChangeSpec{{Kind: changePause}}}, in: running},
		{name: "steer with no job", turn: Turn{Action: actionSteer, Reply: "Paused.", Changes: []ChangeSpec{{Kind: changePause}}}, in: idle, wantErr: ErrInvalidReply},
		{name: "guidance with nothing to add", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeGuidance}}}, in: running, wantErr: ErrInvalidReply},
		{name: "deadline without a date", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeDeadline, Deadline: "soon"}}}, in: running, wantErr: ErrInvalidReply},
		{name: "guidance and resume", turn: Turn{Action: actionSteer, Reply: "Email only, and running again.", Changes: []ChangeSpec{{Kind: changeGuidance, Guidance: []string{"Email only."}}, {Kind: changeResume}}}, in: running},
		{name: "pause and resume together", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changePause}, {Kind: changeResume}}}, in: running, wantErr: ErrInvalidReply},
		{name: "unknown action", turn: Turn{Action: "configure", Reply: "OK."}, in: idle, wantErr: ErrInvalidReply},
		{name: "rule", turn: Turn{Action: actionRule, Reply: "Want this as a rule?", Rule: &RuleSpec{Sentence: "Never call anyone before 9 their time."}}, in: running},
		{name: "rule without a sentence", turn: Turn{Action: actionRule, Reply: "Want this as a rule?", Rule: &RuleSpec{Sentence: " "}}, in: idle, wantErr: ErrInvalidReply},
		{name: "rule missing", turn: Turn{Action: actionRule, Reply: "Want this as a rule?"}, in: idle, wantErr: ErrInvalidReply},
		{name: "reply carrying a rule", turn: Turn{Action: actionReply, Reply: "OK.", Rule: &RuleSpec{Sentence: "x"}}, in: idle, wantErr: ErrInvalidReply},
		{name: "answer with a choice", turn: Turn{Action: actionSteer, Reply: "Booked for the 20th.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Choice: "c2"}}}, in: asking},
		{name: "answer in own words", turn: Turn{Action: actionSteer, Reply: "Got it.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Answer: "Ask her about the 21st"}}}, in: asking},
		{name: "answer and pause", turn: Turn{Action: actionSteer, Reply: "Booked, and paused.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Choice: "c1"}, {Kind: changePause}}}, in: asking},
		{name: "answer to a question that isn't open", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_9", Choice: "c1"}}}, in: asking, wantErr: ErrInvalidReply},
		{name: "answer with a made-up choice", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Choice: "c7"}}}, in: asking, wantErr: ErrInvalidReply},
		{name: "own words where only choices are allowed", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_2", Answer: "maybe"}}}, in: asking, wantErr: ErrInvalidReply},
		{name: "two answers to one question", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Choice: "c1"}, {Kind: changeAnswer, Question: "apr_1", Choice: "c2"}}}, in: asking, wantErr: ErrInvalidReply},
		{name: "answers to two questions", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeAnswer, Question: "apr_1", Choice: "c1"}, {Kind: changeAnswer, Question: "apr_2", Choice: "c1"}}}, in: asking},
		{name: "guidance naming a question", turn: Turn{Action: actionSteer, Reply: "OK.", Changes: []ChangeSpec{{Kind: changeGuidance, Guidance: []string{"x"}, Question: "apr_1"}}}, in: asking, wantErr: ErrInvalidReply},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTurn(tc.turn, tc.in)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("err = %v, want none", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestStringsForListFieldsBecomeLists(t *testing.T) {
	raw := []byte(`{"action":"start","reply":"Plan.","job":{"title":"T","objective":"O","steps":"- Email them\n- Call them","doneWhen":"d","capabilities":"email.send, phone.call"},"changes":[{"kind":"guidance","guidance":"Be brief"}]}`)
	turn, err := parseTurn(modeldriver.Completion{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{{Name: respondToolName, Input: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(turn.Job.Steps, []string{"Email them", "Call them"}) ||
		!slices.Equal(turn.Job.Capabilities, []string{"email.send", "phone.call"}) ||
		!slices.Equal(turn.Changes[0].Guidance, []string{"Be brief"}) {
		t.Fatalf("turn = %+v %+v", turn.Job, turn.Changes)
	}
}

func TestAFormatHintAroundADateIsDropped(t *testing.T) {
	raw := []byte(`{"action":"start","reply":"Plan.","job":{"title":"T","objective":"O","steps":["s"],"doneWhen":"d","due":"^2026-10-17$"}}`)
	turn, err := parseTurn(modeldriver.Completion{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{{Name: respondToolName, Input: raw}}})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Job.Due != "2026-10-17" {
		t.Fatalf("due = %q, want the bare date", turn.Job.Due)
	}
}

func TestATurnMustBeOneRespondCall(t *testing.T) {
	for _, c := range []modeldriver.Completion{
		{Text: "Sure, I'll do that.", StopReason: modeldriver.StopEndTurn},
		{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{{Name: "configure_delegation", Input: []byte(`{}`)}}},
		{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{{Name: respondToolName, Input: []byte(`{"action":"reply","reply":"Hi","extra":1}`)}}},
	} {
		if _, err := parseTurn(c); !errors.Is(err, ErrInvalidReply) {
			t.Fatalf("parseTurn(%+v) = %v, want an invalid reply", c, err)
		}
	}
}

func TestAMissingCapabilityBecomesAQuestionNotASilentCut(t *testing.T) {
	spec := JobSpec{Title: "T", Objective: "Follow up", Steps: []string{"Email", "Call"}, DoneWhen: "Everyone replied", Unavailable: []string{"phone.call", "text messages"},
		Questions: []QuestionSpec{{Text: "How long should I wait?", Choices: []ChoiceSpec{{Label: "3 days", Suggested: true}, {Label: "A week"}}}}}
	draft := draftFor(spec, testCatalog)
	asks := draft.Guidance[len(draft.Guidance)-1]
	for _, want := range []string{"ask_person", "How long should I wait?", "3 days (suggested)", "Phone calls isn't set up in this workspace", "Continue without it (suggested)", "Text messages isn't set up"} {
		if !strings.Contains(asks, want) {
			t.Fatalf("opening questions %q lack %q", asks, want)
		}
	}
	if !strings.HasPrefix(draft.Guidance[0], "The plan the person saw: Email; Call.") {
		t.Fatalf("guidance = %v, want the plan first", draft.Guidance)
	}
}

func TestAnAskShowsNumberedChoices(t *testing.T) {
	got := questionText("One question first.", QuestionSpec{Text: "What should I help with?", Choices: []ChoiceSpec{{Label: "Follow-ups", Suggested: true}, {Label: "Inbox cleanup"}}})
	want := "One question first.\n\nWhat should I help with?\n\n1. Follow-ups (suggested)\n2. Inbox cleanup"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestAChangeKeepsWhatThePersonSetBefore(t *testing.T) {
	due := time.Date(2026, 10, 17, 23, 59, 59, 0, time.UTC)
	m := storage.Mandate{ID: "mnd_1", ConfigVersion: 3, Guidance: []string{"Stay polite."}, Deadline: &due}
	cmds, err := changeCommands([]ChangeSpec{{Kind: changeResume}, {Kind: changeGuidance, Guidance: []string{"Email only."}}}, "Got it.", m)
	if err != nil {
		t.Fatal(err)
	}
	if len(cmds) != 2 || cmds[0].Kind != "configuration" || cmds[1].Kind != changeResume {
		t.Fatalf("commands = %+v, want the configuration first, then the resume", cmds)
	}
	var params struct {
		ExpectedConfigVersion int        `json:"expected_config_version"`
		Guidance              []string   `json:"guidance"`
		Deadline              *time.Time `json:"deadline"`
		Confirmed             bool       `json:"confirmed"`
	}
	if err := json.Unmarshal(cmds[0].Body, &params); err != nil {
		t.Fatal(err)
	}
	if params.ExpectedConfigVersion != 3 || !params.Confirmed ||
		!slices.Equal(params.Guidance, []string{"Stay polite.", "Email only."}) || params.Deadline == nil || !params.Deadline.Equal(due) {
		t.Fatalf("configuration = %+v", params)
	}
	cmds, err = changeCommands([]ChangeSpec{{Kind: changeDeadline, Deadline: "2026-10-24"}}, "Moved.", m)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cmds[0].Body, &params); err != nil {
		t.Fatal(err)
	}
	if !params.Deadline.Equal(time.Date(2026, 10, 24, 23, 59, 59, 0, time.UTC)) || !slices.Equal(params.Guidance, []string{"Stay polite."}) {
		t.Fatalf("deadline change = %+v", params)
	}
}

func TestRespondStreamsOnlyTheReply(t *testing.T) {
	registry := modeldriver.NewRegistry()
	registry.Register("test", planFunc(func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		if !req.RequireTool || len(req.Tools) != 1 || req.Tools[0].Name != respondToolName {
			t.Fatalf("request tools = %+v, require %v; want only respond, required", req.Tools, req.RequireTool)
		}
		for _, args := range []string{`{"action":"start","reply":"Here's`, `{"action":"start","reply":"Here's the plan.","job":{"title":"Chase`} {
			if err := req.OnToolArguments(0, args); err != nil {
				return modeldriver.Completion{}, err
			}
		}
		return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: ptr(invoiceJob())}), nil
	}))
	model, err := NewModel(registry, "test/chat")
	if err != nil {
		t.Fatal(err)
	}
	var shown []string
	turn, err := model.Respond(context.Background(), TurnInput{ThreadID: "thr_1", Message: "Get Acme to pay", Capabilities: testCatalog},
		replyPreview{text: func(d string) error { shown = append(shown, d); return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(shown, "") != "Here's the plan." || turn.Action != actionStart {
		t.Fatalf("shown %q, action %s", shown, turn.Action)
	}
}
