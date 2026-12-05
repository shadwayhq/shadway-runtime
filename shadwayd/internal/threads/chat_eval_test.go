package threads

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// evalTurn is one message of a replayed conversation and what the turn
// must do with it.
type evalTurn struct {
	message    string
	wantAction string
	// check inspects the turn beyond its action; nil checks nothing more.
	check func(t *testing.T, turn Turn)
	// questions are the job's open questions when this message arrives.
	questions []OpenQuestion
}

// priyaQuestion is a question a running job asked: the second choice is the
// one "the 20th" means.
var priyaQuestion = []OpenQuestion{{
	ID: "apr_eval1", Text: "Priya Raman can only do Oct 20, after your Oct 17 deadline. Book it?", Other: true,
	Choices: []OpenChoice{{ID: "c1", Label: "Offer a remote interview Thursday"}, {ID: "c2", Label: "Book Oct 20"}, {ID: "c3", Label: "Skip Priya"}},
}}

func wantAnswer(choice string) func(*testing.T, Turn) {
	return func(t *testing.T, turn Turn) {
		if !slices.ContainsFunc(turn.Changes, func(c ChangeSpec) bool {
			return c.Kind == changeAnswer && c.Question == "apr_eval1" && c.Choice == choice
		}) {
			t.Errorf("changes = %+v, want apr_eval1 answered with %s", turn.Changes, choice)
		}
	}
}

// TestChatEvals replays real conversations against the real chat model.
// They cost money and depend on a provider, so they run only when
// SHADWAYD_CHAT_EVALS=1 and an OpenRouter key is set. Each runs three times,
// because one passing sample says little about a model's behavior.
func TestChatEvals(t *testing.T) {
	key := os.Getenv("SHADWAYD_OPENROUTER_API_KEY")
	if os.Getenv("SHADWAYD_CHAT_EVALS") != "1" || key == "" {
		t.Skip("set SHADWAYD_CHAT_EVALS=1 and SHADWAYD_OPENROUTER_API_KEY to replay against the real model")
	}
	model := evalModel(t, key)
	conversations := map[string][]evalTurn{
		// The 2026-10-07 production chat that ended in "I still don't see
		// anything": a job was drafted four times and never shown.
		"follow-ups with calls unavailable": {
			{
				message:    "Find the emails I sent in the last two weeks that are still waiting on a reply, and follow up with each person by email, then by phone if they still don't answer, until they reply. Tell me what each person said.",
				wantAction: actionStart,
				check: func(t *testing.T, turn Turn) {
					// The catalog name or plain words both make the job ask.
					if !slices.ContainsFunc(turn.Job.Unavailable, func(u string) bool { return strings.Contains(strings.ToLower(u), "phone") }) {
						t.Errorf("unavailable = %v, want phone calls named rather than dropped", turn.Job.Unavailable)
					}
					if !slices.Contains(turn.Job.Apps, "gmail") {
						t.Errorf("apps = %v, want gmail", turn.Job.Apps)
					}
				},
			},
			{message: "Can you stop actually and not do that?", wantAction: actionSteer, check: wantChange(changePause)},
			{message: "Actually, only follow up by email and wait 3 days before each nudge, and carry on.", wantAction: actionSteer, check: wantChange(changeGuidance, changeResume)},
		},
		// The job asked a question; the person answers it by typing.
		"answering the job's question": {
			{message: "Schedule final interviews with the three finalists for the designer role before Oct 17.", wantAction: actionStart},
			{message: "The 20th is fine, go ahead.", wantAction: actionSteer, questions: priyaQuestion, check: wantAnswer("c2")},
		},
		"answering and steering at once": {
			{message: "Schedule final interviews with the three finalists for the designer role before Oct 17.", wantAction: actionStart},
			{message: "Do the remote one on Thursday, and from now on only email people, no calls.", wantAction: actionSteer, questions: priyaQuestion,
				check: func(t *testing.T, turn Turn) { wantAnswer("c1")(t, turn); wantChange(changeGuidance)(t, turn) }},
		},
		"a question while one is open": {
			{message: "Schedule final interviews with the three finalists for the designer role before Oct 17.", wantAction: actionStart},
			{message: "How's it going so far?", wantAction: actionReply, questions: priyaQuestion},
		},
		"a standing policy": {
			{message: "From now on, never call anyone before 9am their time.", wantAction: actionRule,
				check: func(t *testing.T, turn Turn) {
					if !strings.Contains(strings.ToLower(turn.Rule.Sentence), "call") {
						t.Errorf("rule sentence = %q, want it about calls", turn.Rule.Sentence)
					}
				}},
		},
		"a policy for this job only": {
			{message: "Schedule final interviews with the three finalists for the designer role before Oct 17.", wantAction: actionStart},
			{message: "For this one, only email people, don't call them.", wantAction: actionSteer, check: wantChange(changeGuidance)},
		},
		"greeting": {
			{message: "hey, what can you do?", wantAction: actionReply},
		},
		"too vague to start": {
			{message: "help with my email", wantAction: actionAsk},
		},
	}
	// A workspace that has never registered a phone capability at all: the
	// job must still say calls can't happen rather than plan them.
	for run := 1; run <= 3; run++ {
		t.Run("calls with no phone capability/"+strconv.Itoa(run), func(t *testing.T) {
			replayConversation(t, model, []evalTurn{{
				message:    "Find the emails I sent in the last two weeks that are still waiting on a reply, and follow up with each person by email, then by phone if they still don't answer.",
				wantAction: actionStart,
				check: func(t *testing.T, turn Turn) {
					if len(turn.Job.Unavailable) == 0 {
						t.Errorf("unavailable is empty; steps %q plan what the workspace can't do", turn.Job.Steps)
					}
				},
			}}, []Capability{evalCatalog[0], evalCatalog[2]})
		})
	}
	for name, turns := range conversations {
		for run := 1; run <= 3; run++ {
			t.Run(name+"/"+strconv.Itoa(run), func(t *testing.T) {
				replayConversation(t, model, turns, evalCatalog)
			})
		}
	}
}

func wantChange(kinds ...string) func(*testing.T, Turn) {
	return func(t *testing.T, turn Turn) {
		for _, kind := range kinds {
			if !slices.ContainsFunc(turn.Changes, func(c ChangeSpec) bool { return c.Kind == kind }) {
				t.Errorf("changes = %+v, want %s", turn.Changes, kind)
			}
		}
	}
}

func evalModel(t *testing.T, key string) *Model {
	t.Helper()
	order, err := openrouter.ParseProviderOrder(openrouter.DefaultProviderOrder)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := openrouter.New(key, openrouter.WithProviderOrder(order),
		openrouter.WithModelFeatures(map[string][]modeldriver.Feature{"deepseek/deepseek-v4.1-flash": {modeldriver.FeatureTools}}))
	if err != nil {
		t.Fatal(err)
	}
	registry := modeldriver.NewRegistry()
	registry.Register("openrouter", driver)
	model, err := NewModel(registry, "openrouter/deepseek/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// replayConversation runs each message through the same generate-and-retry
// path a real reply takes, and moves a stand-in job through the states the
// runtime would.
// evalCatalog is a workspace with email and a browser, and phone calls
// turned off.
var evalCatalog = []Capability{
	{Name: "email.send", Description: "Send an email from the workspace", Status: "active", ExecutionMode: "available"},
	{Name: "phone.call", Description: "Phone calls", Status: "active", ExecutionMode: "unavailable"},
	{Name: "browser.run", Description: "Use a web browser on public pages", Status: "active", ExecutionMode: "available"},
}

func replayConversation(t *testing.T, model *Model, turns []evalTurn, catalog []Capability) {
	var (
		history []Message
		job     map[string]any
	)
	for i, et := range turns {
		in := TurnInput{
			ThreadID: "thr_eval_" + strconv.Itoa(os.Getpid()), Messages: history, Message: et.message, Capabilities: catalog,
			Apps: []ConnectedApp{{ID: "gmail", Name: "Gmail"}}, Today: "Wednesday 2026-10-07",
		}
		if job != nil {
			in.Job, _ = json.Marshal(job)
			in.Questions = et.questions
		}
		var (
			turn Turn
			err  error
		)
		for attempt := 1; attempt <= maxGenerationAttempts; attempt++ {
			turn, err = model.Respond(context.Background(), in, replyPreview{})
			if err == nil {
				err = validateTurn(turn, in)
			}
			if err == nil {
				break
			}
			t.Logf("attempt %d rejected: %v; reply %q", attempt, err, turn.Reply)
			in.Correction = correctionFor(err)
		}
		if err != nil {
			t.Fatalf("turn %d (%q): %v", i+1, et.message, err)
		}
		if turn.Action != et.wantAction {
			t.Fatalf("turn %d (%q): action %s, want %s; reply %q", i+1, et.message, turn.Action, et.wantAction, turn.Reply)
		}
		if et.check != nil {
			et.check(t, turn)
		}
		text := turn.Reply
		switch turn.Action {
		case actionStart:
			text = planText(turn.Reply, *turn.Job)
			job = map[string]any{"id": "mnd_eval", "status": "working", "objective": turn.Job.Objective,
				"current_state": map[string]any{"summary": "Reading sent mail from the last two weeks."}}
		case actionAsk:
			text = questionText(turn.Reply, *turn.Question)
		}
		for _, c := range turn.Changes {
			switch c.Kind {
			case changePause:
				job["status"] = "paused"
			case changeResume:
				job["status"] = "working"
			case changeCancel:
				job = nil
			}
		}
		if strings.TrimSpace(text) == "" {
			t.Fatalf("turn %d: empty reply", i+1)
		}
		history = append(history, Message{Role: "user", Text: et.message}, Message{Role: "assistant", Text: text})
	}
}
