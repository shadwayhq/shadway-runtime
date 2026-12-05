package runtimeadapt

import (
	"context"
	"reflect"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/classify"
)

type countingJudge struct{ calls int }

func (c *countingJudge) Judge(context.Context, shadway.JudgeRequest) (shadway.Judgment, error) {
	c.calls++
	return shadway.Judgment{}, nil
}

func TestFreeTextKeys(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		roles  map[string]shadway.ParamRole
		want   []string
	}{
		{"declared free text", map[string]any{"body": "Hi there.", "subject": "Hello", "to": "a@example.com"},
			map[string]shadway.ParamRole{"body": shadway.RoleFreeText, "subject": shadway.RoleFreeText, "to": shadway.RoleRecipient}, []string{"body", "subject"}},
		{"declared non-text roles skipped", map[string]any{"thread_id": "t 1", "note": "some words"},
			map[string]shadway.ParamRole{"thread_id": shadway.RoleRecord, "note": shadway.RoleNone}, nil},
		{"legacy prose is judged, ids and addresses are not", map[string]any{"message": "We will pay tomorrow.", "id": "rec_1", "dest": "https://example.com/a", "code": "ABC-123"}, nil, []string{"message"}},
		{"empty text skipped", map[string]any{"body": "  "}, map[string]shadway.ParamRole{"body": shadway.RoleFreeText}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := freeTextKeys(tc.params, tc.roles); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("freeTextKeys = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestJudgeMessageSkipsWhatItMustNotSend proves the judge is never asked about
// an internal action or about text labelled above public; the latter records a
// failure so the requirements layer asks a person.
func TestJudgeMessageSkipsWhatItMustNotSend(t *testing.T) {
	roles := map[string]shadway.ParamRole{"body": shadway.RoleFreeText}
	j := &countingJudge{}
	r := (&ActionResolver{}).WithJudge(j)

	internal := shadway.Action{Name: "notes.write", Params: map[string]any{"body": "Call Ana."}}
	if err := r.judgeMessage(context.Background(), agent.Task{}, agent.State{}, &internal, roles); err != nil || internal.Judgment != nil {
		t.Fatalf("internal action judged: %v %+v", err, internal.Judgment)
	}

	restricted := shadway.Action{
		Name: "email.send", Params: map[string]any{"body": "Her SSN ends 1234."}, Audience: []string{"a@example.com"},
		ParamLabels: map[string]shadway.SecurityLabel{"body": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityRestricted}},
	}
	if err := r.judgeMessage(context.Background(), agent.Task{}, agent.State{}, &restricted, roles); err != nil {
		t.Fatal(err)
	}
	if restricted.Judgment == nil || restricted.Judgment.Failure != failureRestrictedText {
		t.Fatalf("restricted text judgment = %+v, want a restricted_text failure", restricted.Judgment)
	}
	if j.calls != 0 {
		t.Fatalf("judge called %d times, want 0", j.calls)
	}

	none := (&ActionResolver{})
	external := shadway.Action{Name: "email.send", Params: map[string]any{"body": "Hi."}, Audience: []string{"a@example.com"}}
	if err := none.judgeMessage(context.Background(), agent.Task{}, agent.State{}, &external, roles); err != nil || external.Judgment != nil {
		t.Fatalf("no judge configured recorded a judgment: %v %+v", err, external.Judgment)
	}
}

// judgmentOf is one instruction sentence answered at the given confidence,
// committing and revealing nothing.
func judgmentOf(confidence float64, kind string) shadway.Judgment {
	return shadway.Judgment{Answers: []shadway.Answer{
		{QuestionID: classify.QuestionCommits, Kind: shadway.QuestionYesNo, Yes: 0.01, Confidence: 0.99},
		{QuestionID: classify.QuestionReveals, Kind: shadway.QuestionYesNo, Yes: 0.01, Confidence: 0.99},
		{QuestionID: classify.SentenceKindID(0), Kind: shadway.QuestionChoice, Choice: kind, Confidence: confidence},
	}}
}

// TestSecondOpinion proves a failed judgment is asked once more, a second
// answer decides, and an unsure answer is not re-asked: it no longer asks the
// person, so there is nothing to settle.
func TestSecondOpinion(t *testing.T) {
	failed := shadway.Judgment{Failure: "unavailable"}
	cases := []struct {
		name     string
		answers  []shadway.Judgment
		wantRule string
		wantAsks int
	}{
		{name: "sure first", answers: []shadway.Judgment{judgmentOf(0.95, classify.SentenceInstruction)}, wantRule: classify.RuleJudgedHarmless, wantAsks: 1},
		{name: "unsure runs without a second ask", answers: []shadway.Judgment{judgmentOf(0.3, classify.SentencePromise)}, wantRule: classify.RuleJudgedHarmless, wantAsks: 1},
		{name: "failed then finds a promise", answers: []shadway.Judgment{failed, judgmentOf(0.95, classify.SentencePromise)}, wantRule: classify.RulePromise, wantAsks: 2},
		{name: "failed twice runs", answers: []shadway.Judgment{failed, failed}, wantRule: classify.RuleJudgeFailed, wantAsks: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asks := 0
			got := withSecondOpinion(func() shadway.Judgment {
				asks++
				return tc.answers[asks-1]
			})
			if rule := classify.DecideMessage(got, classify.DefaultPolicy()).Rule; rule != tc.wantRule || asks != tc.wantAsks {
				t.Fatalf("rule %s after %d asks, want %s after %d", rule, asks, tc.wantRule, tc.wantAsks)
			}
		})
	}
}
