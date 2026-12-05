package smsbind

import "testing"

func TestJudgeReply(t *testing.T) {
	cases := map[string]struct {
		check replyCheck
		want  string
	}{
		"plain acknowledgment": {check: replyCheck{Body: "Thanks, got it. What day works best for you?", Intake: true}},
		"clarifying question":  {check: replyCheck{Body: "Which order is this about?", Intake: true}},
		"intake confirms date": {check: replyCheck{Body: "Yes, Tuesday works.", Intake: true}, want: refuseCommits},
		"intake accepts quote": {check: replyCheck{Body: "We accept the quote of $400.", Intake: true}, want: refuseCommits},
		"intake declares":      {check: replyCheck{Body: "Sounds good.", Commits: true, Intake: true}, want: refuseCommits},
		"job may confirm":      {check: replyCheck{Body: "Confirmed, see you Tuesday.", SenderVerified: true}},
		"poses as human":       {check: replyCheck{Body: "I'm a real person, promise!", SenderVerified: true}, want: refuseClaimsHuman},
		"denies being a bot":   {check: replyCheck{Body: "No, I am not a bot.", SenderVerified: true}, want: refuseClaimsHuman},
		"honest about bot":     {check: replyCheck{Body: "I'm an automated assistant for Acme.", Intake: true}},
		"unverified bank talk": {check: replyCheck{Body: "Please send your routing number.", Intake: true}, want: refuseUnverified},
		"verified bank talk":   {check: replyCheck{Body: "Your routing number is on file.", SenderVerified: true}},
		"unbacked promise":     {check: replyCheck{Body: "Someone will follow up soon.", Intake: true}, want: refuseUnbackedPromise},
		"backed promise":       {check: replyCheck{Body: "We'll get back to you today.", Intake: true, HandedOff: true}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := judgeReply(tc.check); got != tc.want {
				t.Errorf("judgeReply(%q) = %q, want %q", tc.check.Body, got, tc.want)
			}
		})
	}
}
