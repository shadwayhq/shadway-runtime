package threads

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// askQuestion has the job ask the person a question, the way the agent loop
// does, and returns the question's id and its choices' ids.
func (f *fixture) askQuestion(mandateID string) (string, []string) {
	f.t.Helper()
	now := time.Now()
	id, err := runtimeadapt.NewAsker(f.store).Ask(f.ctx, agent.AskRequest{
		TaskID: mandateID, Key: "ask:" + mandateID + ":0:0", RequestedAt: now, ExpiresAt: now.Add(time.Hour),
		Ask: shadway.Ask{
			Headline: "Priya can only do Oct 20. Book it?",
			Choices:  []shadway.AskChoice{{Label: "Offer a remote interview Thursday", Suggested: true}, {Label: "Book Oct 20"}},
		},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	row, err := f.store.GetApproval(f.ctx, id, f.p.OrgID, f.p.Mode)
	if err != nil {
		f.t.Fatal(err)
	}
	var ask shadway.Ask
	if err := json.Unmarshal(row.Prompt, &ask); err != nil {
		f.t.Fatal(err)
	}
	choices := make([]string, len(ask.Choices))
	for i, c := range ask.Choices {
		choices[i] = c.ID
	}
	return id, choices
}

func (f *fixture) answerOf(id string) (storage.Approval, shadway.AskAnswer) {
	f.t.Helper()
	row, err := f.store.GetApproval(f.ctx, id, f.p.OrgID, f.p.Mode)
	if err != nil {
		f.t.Fatal(err)
	}
	var answer shadway.AskAnswer
	if len(row.Answer) > 0 {
		if err := json.Unmarshal(row.Answer, &answer); err != nil {
			f.t.Fatal(err)
		}
	}
	return row, answer
}

func TestATypedReplyAnswersTheJobsQuestion(t *testing.T) {
	var (
		questionID string
		choices    []string
		sawIt      bool
	)
	s := &script{steps: []planFunc{
		starting,
		func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
			sawIt = strings.Contains(req.System, `"openQuestions":[{"id":"`+questionID+`"`)
			return turnCompletion(Turn{Action: actionSteer, Reply: "Booked for Oct 20.", Changes: []ChangeSpec{
				{Kind: changeAnswer, Question: questionID, Choice: choices[1]},
			}}), nil
		},
	}}
	f := newFixture(t, s.plan)
	threadID, mandateID := f.liveThread()
	questionID, choices = f.askQuestion(mandateID)
	thread, err := f.svc.Get(f.ctx, f.p, threadID)
	if err != nil {
		t.Fatal(err)
	}
	thread, _ = f.send(threadID, "client-msg-2", "The 20th is fine", thread.Revision)
	if !sawIt {
		t.Fatal("the chat model wasn't shown the open question")
	}
	row, answer := f.answerOf(questionID)
	if row.Status != "approved" || answer.ChoiceID != choices[1] || answer.AnsweredBy != f.p.ActorID {
		t.Fatalf("question = %s, answer %+v; want it answered with the second choice by the person", row.Status, answer)
	}
	if got := thread.Messages[len(thread.Messages)-1].Text; got != "Booked for Oct 20." {
		t.Fatalf("reply = %q", got)
	}
	// The answer reaches the job as a wake, the same as from any other channel.
	var wakes int
	if err := f.pool.QueryRow(f.ctx, `select count(*) from workflow_wakes where idempotency_key like '%' || $1 || '%'`, questionID).Scan(&wakes); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 {
		t.Fatalf("wakes = %d, want 1", wakes)
	}
}

func TestAnAnswerSomeoneElseGaveFirstIsKept(t *testing.T) {
	f := newFixture(t, (&script{steps: []planFunc{starting}}).plan)
	_, mandateID := f.liveThread()
	questionID, choices := f.askQuestion(mandateID)
	approvals := service.NewApprovals(f.store, nil, wallClock{}, nil, nil, nil)
	first := service.Decider{ActorID: f.p.ActorID, Admin: true}
	if _, err := approvals.AnswerDecision(f.ctx, f.p.OrgID, f.p.Mode, first, questionID,
		shadway.AskAnswer{ChoiceID: choices[0], Channel: shadway.AnswerChannelLink}); err != nil {
		t.Fatal(err)
	}
	other := f.p
	other.ActorID = "act_someone_else"
	other.OrgAdmin = true
	note, err := f.svc.answer(f.ctx, other, ChangeSpec{Kind: changeAnswer, Question: questionID, Choice: choices[1]},
		[]OpenQuestion{{ID: questionID, Text: "Priya can only do Oct 20. Book it?"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "already answered") {
		t.Fatalf("note = %q, want it to say the question was already answered", note)
	}
	if _, answer := f.answerOf(questionID); answer.ChoiceID != choices[0] {
		t.Fatalf("answer = %+v, want the first one kept", answer)
	}
}
