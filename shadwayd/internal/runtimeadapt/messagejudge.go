package runtimeadapt

import (
	"context"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/classify"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/judge"
)

// Message judgment. An outward action's prose is judged here, in the proposal
// compiler, because this is where a model call is allowed: the agent loop runs
// compile inside a durable step, so the answer is recorded with the compiled
// action and every replay reads the same value. The requirements layer then
// reads action.Judgment in the workflow body and never calls a model.
//
// The judgment can only add a pause. The deterministic figure and contact-detail
// checks still run first; an action no judge is configured for carries no
// judgment and is decided exactly as before.

// Failure codes this compiler records on a judgment it could not ask for.
const (
	failureTooLong        = "too_long"
	failureRestrictedText = "restricted_text"
)

// WithJudge attaches the judge the compiler asks about outward prose. A nil
// judge leaves the compiler exactly as it was.
func (r *ActionResolver) WithJudge(j shadway.Judge) *ActionResolver {
	r.judge = j
	return r
}

// judgeMessage records a message judgment on an outward action that carries
// free text. The text of a param labelled more than public is never sent: the
// action records a failure instead, and the information-flow check denies
// such a send regardless.
//
// A call is not judged. Its objective is a brief to the voice agent, which no
// one outside reads; what the agent agrees to live is gated by the in-call
// commit check, and what the job reports by the narration's grounding.
func (r *ActionResolver) judgeMessage(ctx context.Context, task agent.Task, state agent.State, action *shadway.Action, roles map[string]shadway.ParamRole) error {
	if r.judge == nil || len(action.Audience) == 0 || action.Name == phone.ActionCall {
		return nil
	}
	keys := freeTextKeys(action.Params, roles)
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		if action.ParamLabels[key].Normalized().Confidentiality != shadway.ConfidentialityPublic {
			action.Judgment = &shadway.Judgment{Source: shadway.JudgmentRules, Failure: failureRestrictedText}
			return nil
		}
	}
	spec := shadway.ActionSpec{Name: action.Name, Effect: action.Effect}
	for _, key := range keys {
		spec.Params = append(spec.Params, shadway.ParamSpec{Key: key, Type: shadway.ParamString, Role: shadway.RoleFreeText})
	}
	// No sources: whether a fact is backed is the planner's grounding, not a
	// reason to ask; the judgment looks only for promises and disclosures.
	req, ok := classify.MessageRequest(classify.BuildCard(*action, spec, nil), nil)
	if !ok {
		action.Judgment = &shadway.Judgment{Source: shadway.JudgmentRules, Failure: failureTooLong}
		return nil
	}
	tm, err := r.store.LoadMandateForTask(ctx, task.ID)
	if err != nil {
		return err
	}
	judged := admission.WithIdentity(ctx, admission.Identity{OrgID: tm.OrgID, Mode: tm.Mode})
	j := withSecondOpinion(func() shadway.Judgment { return judge.Ask(judged, r.judge, req) })
	if j.Failure == judge.FailureNotConfigured {
		return nil
	}
	action.Judgment = &j
	return nil
}

// withSecondOpinion asks once more when the judge failed (unavailable, a
// malformed reply): a passing outage is no finding, and a retry may still find
// a promise the first call never got to. A second failure lets the message
// go, as [classify.DecideMessage] does with any failed judgment.
func withSecondOpinion(ask func() shadway.Judgment) shadway.Judgment {
	j := ask()
	if j.Failure == "" || j.Failure == judge.FailureNotConfigured {
		return j
	}
	if again := ask(); again.Failure == "" {
		return again
	}
	return j
}

// freeTextKeys returns the params whose text an outside party reads, sorted: a
// declared free-text param, or, for a param with no declared role, any string
// that reads as prose (contains a space) and is not itself a destination.
func freeTextKeys(params map[string]any, roles map[string]shadway.ParamRole) []string {
	var keys []string
	for key, val := range params {
		text, ok := val.(string)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		switch roles[key] {
		case shadway.RoleFreeText:
			keys = append(keys, key)
		case "":
			if _, dest := classify.ParseDestination(text); !dest && strings.ContainsAny(strings.TrimSpace(text), " \n") {
				keys = append(keys, key)
			}
		}
	}
	sort.Strings(keys)
	return keys
}
