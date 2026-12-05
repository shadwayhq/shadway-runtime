package smsbind

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
)

// yesJudge answers every yes/no question with the probability set for its id
// (default 0.02), or fails.
type yesJudge struct {
	yes   map[string]float64
	err   error
	asked []string
}

func (y *yesJudge) Judge(_ context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	if y.err != nil {
		return shadway.Judgment{}, y.err
	}
	j := shadway.Judgment{Source: shadway.JudgmentModel}
	for _, q := range req.Questions {
		y.asked = append(y.asked, q.ID)
		p, ok := y.yes[q.ID]
		if !ok {
			p = 0.02
		}
		j.Answers = append(j.Answers, shadway.Answer{QuestionID: q.ID, Kind: q.Kind, Yes: p})
	}
	return j.Normalize(), nil
}

// TestJudgeReplyWith proves the judged check only adds refusals: paraphrases
// the patterns miss are refused, a clean reply goes out, an unsure answer
// refuses, a failing judge refuses as unchecked, and no judge adds nothing.
func TestJudgeReplyWith(t *testing.T) {
	intake := replyCheck{Body: "Consider it handled on our end.", Intake: true}
	cases := []struct {
		name      string
		judge     shadway.Judge
		check     replyCheck
		want      string
		wantAsked []string
	}{
		{"no judge adds nothing", nil, intake, "", nil},
		{"paraphrased commitment", &yesJudge{yes: map[string]float64{"commits": 0.9}}, intake, refuseCommits, []string{"claims_human", "sensitive", "commits", "follow_up"}},
		{"clean intake reply", &yesJudge{}, replyCheck{Body: "Which order is this about?", Intake: true}, "", []string{"claims_human", "sensitive", "commits", "follow_up"}},
		{"unsure answer refuses", &yesJudge{yes: map[string]float64{"claims_human": 0.4}}, intake, refuseClaimsHuman, nil},
		{"non-English sensitive ask to unverified sender", &yesJudge{yes: map[string]float64{"sensitive": 0.95}}, replyCheck{Body: "Envíe su número de cuenta."}, refuseUnverified, []string{"claims_human", "sensitive"}},
		{"verified job reply asks only about posing as human", &yesJudge{}, replyCheck{Body: "Confirmed.", SenderVerified: true}, "", []string{"claims_human"}},
		{"failing judge refuses unchecked", &yesJudge{err: errors.New("down")}, intake, refuseUnchecked, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := judgeReplyWith(context.Background(), tc.judge, admission.Identity{OrgID: "org_1", Mode: "test"}, tc.check)
			if got != tc.want {
				t.Fatalf("judgeReplyWith = %q, want %q", got, tc.want)
			}
			if y, ok := tc.judge.(*yesJudge); ok && tc.wantAsked != nil && len(y.asked) != len(tc.wantAsked) {
				t.Fatalf("asked %v, want %v", y.asked, tc.wantAsked)
			}
		})
	}
}
