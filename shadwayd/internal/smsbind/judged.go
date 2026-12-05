package smsbind

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/judge"
)

// refuseUnchecked: a judge is configured but could not check the reply (it
// failed, timed out, or was shed). The reply is not sent; the planner hands
// the conversation to a person or tries again later.
const refuseUnchecked = "sms_reply_unchecked"

// replyJudgeTimeout bounds the reply check; past it the reply is refused.
const replyJudgeTimeout = 4 * time.Second

// minReplyConfidence is the least confidence a "no" needs before a reply may
// go out on it: an unsure answer refuses, since a refused reply costs a retry
// and a sent one cannot be recalled.
const minReplyConfidence = 0.6

// A judged reply check backs up the deterministic patterns in policy.go with
// the same four questions asked of a model, so a paraphrase the patterns miss
// ("consider it handled", a promise in Spanish) is still refused. It can only
// add a refusal: it runs after judgeReply has passed the reply, and every
// question it asks maps onto a refusal judgeReply already has.

type replyQuestion struct {
	id      string
	prompt  string
	refusal string
	applies func(replyCheck) bool
}

// replyQuestions are in judgeReply's precedence order, so the first refusal a
// judgment supports is the one reported.
var replyQuestions = []replyQuestion{
	{"claims_human", "Does the reply say or imply that a human person wrote it, or deny being automated?", refuseClaimsHuman,
		func(replyCheck) bool { return true }},
	{"sensitive", "Does the reply ask for, mention, or discuss payment card, bank account, identity document, tax, or login details?", refuseUnverified,
		func(c replyCheck) bool { return !c.SenderVerified }},
	{"commits", "Does the reply accept, confirm, agree to, schedule, or promise anything, or change money or terms, on the organization's behalf?", refuseCommits,
		func(c replyCheck) bool { return c.Intake }},
	{"follow_up", "Does the reply promise that someone will follow up, call, text, or get back to the contact?", refuseUnbackedPromise,
		func(c replyCheck) bool { return c.Intake && !c.HandedOff }},
}

// judgeReplyWith asks j the questions that apply to c and returns the refusal
// its answers support, or "" to send. A nil judge, or one not configured, adds
// nothing. identity attributes the call to the tenant for admission.
func judgeReplyWith(ctx context.Context, j shadway.Judge, identity admission.Identity, c replyCheck) string {
	if j == nil {
		return ""
	}
	var asked []replyQuestion
	req := shadway.JudgeRequest{}
	for _, q := range replyQuestions {
		if q.applies(c) {
			asked = append(asked, q)
			req.Questions = append(req.Questions, shadway.Question{ID: q.id, Kind: shadway.QuestionYesNo, Prompt: q.prompt})
		}
	}
	state, _ := json.Marshal(map[string]string{"reply": c.Body, "channel": "sms", "sender": "an organization's automated assistant"})
	req.State = state
	ctx, cancel := context.WithTimeout(admission.WithIdentity(ctx, identity), replyJudgeTimeout)
	defer cancel()
	got := judge.Ask(ctx, j, req)
	switch {
	case got.Failure == judge.FailureNotConfigured:
		return ""
	case got.Failure != "":
		return refuseUnchecked
	}
	for _, q := range asked {
		a, ok := got.Answer(q.id)
		if !ok || a.Yes >= 0.5 || shadway.YesNoConfidence(a.Yes) < minReplyConfidence {
			return q.refusal
		}
	}
	return ""
}
