package agent

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
)

func messageJudgment(kind, source string, commits float64, failure string) *shadway.Judgment {
	j := shadway.Judgment{Source: shadway.JudgmentModel, Failure: failure}
	if failure == "" {
		j.Answers = []shadway.Answer{
			{QuestionID: classify.SentenceKindID(0), Kind: shadway.QuestionChoice, Choice: kind, Confidence: 0.95},
			{QuestionID: classify.SentenceSourceID(0), Kind: shadway.QuestionChoice, Choice: source, Confidence: 0.95},
			{QuestionID: classify.QuestionCommits, Kind: shadway.QuestionYesNo, Yes: commits},
			{QuestionID: classify.QuestionReveals, Kind: shadway.QuestionYesNo, Yes: 0.02},
		}
	}
	j = j.Normalize()
	return &j
}

// TestApplyRequirementsReadsRecordedMessageJudgment proves the requirements
// layer honors the message judgment the compiler recorded, reading it only: a
// confident promise pauses an allowed action; an unbacked fact, a failed
// judgment, a clean one or none at all change nothing; and a denial stays a
// denial.
func TestApplyRequirementsReadsRecordedMessageJudgment(t *testing.T) {
	low := &shadway.Consequence{Level: shadway.ConsequenceLow, Reversible: true}
	allow := shadway.Decision{Verdict: shadway.Allow}
	cases := []struct {
		name        string
		judgment    *shadway.Judgment
		decision    shadway.Decision
		wantVerdict shadway.Verdict
		wantReason  string
	}{
		{"no judgment is decided as before", nil, allow, shadway.Allow, ""},
		{"backed fact runs", messageJudgment(classify.SentenceFact, "asr_1", 0.05, ""), allow, shadway.Allow, ""},
		{"promise pauses", messageJudgment(classify.SentencePromise, classify.SourceNone, 0.9, ""), allow, shadway.Pause, "requirements:message_promise"},
		{"unbacked fact runs", messageJudgment(classify.SentenceFact, classify.SourceNone, 0.05, ""), allow, shadway.Allow, ""},
		{"failed judgment runs", messageJudgment("", "", 0, "unavailable"), allow, shadway.Allow, ""},
		{"a judgment never widens a denial", messageJudgment(classify.SentenceFact, "asr_1", 0.05, ""), shadway.Decision{Verdict: shadway.Deny, Reason: "no_capability"}, shadway.Deny, "no_capability"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action := shadway.Action{
				Name: "email.send", Params: map[string]any{"body": "Your balance is settled."},
				Audience: []string{"ana@example.com"}, Consequence: low, Judgment: tc.judgment,
			}
			got, _, err := ApplyRequirements(Task{}, &State{}, action, tc.decision, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.Verdict != tc.wantVerdict || got.Reason != tc.wantReason {
				t.Fatalf("decision = %s %q, want %s %q", got.Verdict, got.Reason, tc.wantVerdict, tc.wantReason)
			}
		})
	}
}
