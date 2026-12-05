package shadway

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestQuestionValidate(t *testing.T) {
	opts := func(names ...string) []Option {
		out := make([]Option, 0, len(names))
		for _, n := range names {
			out = append(out, Option{Name: n})
		}
		return out
	}
	many := make([]Option, maxChoiceOptions+1)
	for i := range many {
		many[i] = Option{Name: strings.Repeat("x", i+1)}
	}
	cases := []struct {
		name    string
		q       Question
		wantErr bool
	}{
		{"yes/no", Question{ID: "on_task", Kind: QuestionYesNo, Prompt: "Is it?"}, false},
		{"choice", Question{ID: "class", Kind: QuestionChoice, Prompt: "Which?", Options: opts("a", "b")}, false},
		{"score", Question{ID: "risk", Kind: QuestionScore, Prompt: "How?", Options: opts("low", "high")}, false},
		{"bad id", Question{ID: "On Task", Kind: QuestionYesNo, Prompt: "Is it?"}, true},
		{"no prompt", Question{ID: "x", Kind: QuestionYesNo}, true},
		{"yes/no with options", Question{ID: "x", Kind: QuestionYesNo, Prompt: "?", Options: opts("a", "b")}, true},
		{"one option", Question{ID: "x", Kind: QuestionChoice, Prompt: "?", Options: opts("a")}, true},
		{"too many options", Question{ID: "x", Kind: QuestionChoice, Prompt: "?", Options: many}, true},
		{"duplicate option", Question{ID: "x", Kind: QuestionChoice, Prompt: "?", Options: opts("a", "a")}, true},
		{"unknown kind", Question{ID: "x", Kind: "rank", Prompt: "?", Options: opts("a", "b")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.q.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestJudgeRequestValidate(t *testing.T) {
	q := Question{ID: "on_task", Kind: QuestionYesNo, Prompt: "Is it?"}
	cases := []struct {
		name    string
		req     JudgeRequest
		wantErr bool
	}{
		{"ok", JudgeRequest{State: TextState("hi"), Questions: []Question{q}}, false},
		{"no state", JudgeRequest{Questions: []Question{q}}, true},
		{"bad json", JudgeRequest{State: json.RawMessage("{"), Questions: []Question{q}}, true},
		{"no questions", JudgeRequest{State: TextState("hi")}, true},
		{"duplicate ids", JudgeRequest{State: TextState("hi"), Questions: []Question{q, q}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.req.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestYesNoConfidence pins the derived confidence a yes/no answer carries: a
// coin flip is no confidence, certainty either way is full confidence.
func TestYesNoConfidence(t *testing.T) {
	cases := []struct {
		yes, want float64
	}{
		{0.5, 0}, {1, 1}, {0, 1}, {0.75, 0.5}, {0.25, 0.5}, {0.95, 0.9},
	}
	for _, tc := range cases {
		if got := YesNoConfidence(tc.yes); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("YesNoConfidence(%v) = %v, want %v", tc.yes, got, tc.want)
		}
	}
}

func TestJudgmentNormalizeAndAnswer(t *testing.T) {
	j := Judgment{Source: JudgmentModel, Answers: []Answer{
		{QuestionID: "z", Kind: QuestionYesNo, Yes: 0.9},
		{QuestionID: "a", Kind: QuestionChoice, Choice: "pay", Confidence: 0.8},
	}}.Normalize()
	if j.Answers[0].QuestionID != "a" || j.Answers[1].QuestionID != "z" {
		t.Fatalf("answers not sorted: %+v", j.Answers)
	}
	z, ok := j.Answer("z")
	if !ok || math.Abs(z.Confidence-0.8) > 1e-9 {
		t.Fatalf("Answer(z) = %+v, %v; want derived confidence 0.8", z, ok)
	}
	if _, ok := j.Answer("m"); ok {
		t.Fatal("Answer(m) found an answer that was never given")
	}
}

// TestJudgmentCheck proves a judge's output is validated as untrusted input:
// anything the decision table could not interpret is rejected.
func TestJudgmentCheck(t *testing.T) {
	questions := []Question{
		{ID: "class", Kind: QuestionChoice, Prompt: "?", Options: []Option{{Name: "pay"}, {Name: "fill"}}},
		{ID: "on_task", Kind: QuestionYesNo, Prompt: "?"},
		{ID: "risk", Kind: QuestionScore, Prompt: "?", Options: []Option{{Name: "low"}, {Name: "mid"}, {Name: "high"}}},
	}
	good := func() Judgment {
		return Judgment{Source: JudgmentModel, Answers: []Answer{
			{QuestionID: "class", Kind: QuestionChoice, Choice: "pay", Probabilities: map[string]float64{"pay": 0.9, "fill": 0.1}, Confidence: 0.8},
			{QuestionID: "on_task", Kind: QuestionYesNo, Yes: 0.9},
			{QuestionID: "risk", Kind: QuestionScore, Choice: "mid", Score: 1.2, Confidence: 0.7},
		}}.Normalize()
	}
	cases := []struct {
		name    string
		mutate  func(*Judgment)
		wantErr bool
	}{
		{"valid", func(*Judgment) {}, false},
		{"missing answer", func(j *Judgment) { j.Answers = j.Answers[:2] }, true},
		{"choice not an option", func(j *Judgment) { j.Answers[0].Choice = "delete" }, true},
		{"probability for unknown option", func(j *Judgment) { j.Answers[0].Probabilities["delete"] = 0.1 }, true},
		{"kind mismatch", func(j *Judgment) { j.Answers[1].Kind = QuestionChoice }, true},
		{"yes out of range", func(j *Judgment) { j.Answers[1].Yes = 1.5 }, true},
		{"nan confidence", func(j *Judgment) { j.Answers[0].Confidence = math.NaN() }, true},
		{"score out of range", func(j *Judgment) { j.Answers[2].Score = 3 }, true},
		{"renamed answer", func(j *Judgment) { j.Answers[2].QuestionID = "riskier" }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := good()
			tc.mutate(&j)
			if err := j.Check(questions); (err != nil) != tc.wantErr {
				t.Fatalf("Check() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestActionEncodingUnchangedWithoutJudgment proves adding the Judgment field
// changes nothing for an action that carries none: approvals bind to a digest
// over the action's JSON, and ledger entries hash it, so an unjudged action
// must encode exactly as it did before the field existed.
func TestActionEncodingUnchangedWithoutJudgment(t *testing.T) {
	a := Action{Name: "email.send", Params: map[string]any{"to": []string{"a@example.com"}}, Effect: EffectWrite}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"name":"email.send","params":{"to":["a@example.com"]},"effect":"write"}`
	if string(raw) != want {
		t.Fatalf("encoding = %s, want %s", raw, want)
	}
	a.Judgment = &Judgment{Source: JudgmentRules}
	raw, err = json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"judgment":{"source":"rules"}`) {
		t.Fatalf("judged action does not carry its judgment: %s", raw)
	}
}
