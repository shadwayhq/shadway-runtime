package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// AnswerDecision settles a decision with a person's answer, from any channel.
// The first answer wins: the row is resolved and the job's wake enqueued in
// one transaction, so a committed answer always reaches the job, and a later
// answer from another channel changes nothing. It returns the row that won,
// which a caller compares to tell "answered" from "already answered".
func (s *Approvals) AnswerDecision(ctx context.Context, orgID, mode string, decider Decider, id string, answer shadway.AskAnswer) (storage.Approval, error) {
	current, err := s.store.GetApproval(ctx, id, orgID, mode)
	if err != nil {
		return storage.Approval{}, err
	}
	if current.Kind != storage.ApprovalKindDecision {
		return storage.Approval{}, &ontology.Error{
			Code: ontology.CodeInvalidState, Msg: "only a decision takes an answer; approve or reject this request",
		}
	}
	if current.Status != "pending" {
		return current, nil
	}
	prompt, err := decodePrompt(current)
	if err != nil {
		return storage.Approval{}, err
	}
	answer.Text = strings.TrimSpace(answer.Text)
	answer.Note = strings.TrimSpace(answer.Note)
	if err := prompt.ValidateAnswer(answer); err != nil {
		return storage.Approval{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Param: "answer", Msg: err.Error()}
	}
	if err := mayDecide(ctx, s.store, orgID, mode, decider, current.Route); err != nil {
		return storage.Approval{}, err
	}

	now := s.clock.Now().UTC()
	answer.AnsweredBy = decider.label()
	answer.AnsweredAt = now
	answerJSON, err := json.Marshal(answer)
	if err != nil {
		return storage.Approval{}, fmt.Errorf("service: encode answer %s: %w", id, err)
	}
	decision, err := json.Marshal(gen.ApprovalDecision{
		Outcome: gen.ApprovalDecisionOutcomeApproved, DecidedBy: decider.label(), DecidedAt: now,
	})
	if err != nil {
		return storage.Approval{}, fmt.Errorf("service: encode decision %s: %w", id, err)
	}
	write, err := s.store.ResolveApproval(ctx, id, orgID, mode, storage.ApprovalResolution{
		Status: "approved", Decision: decision, Answer: answerJSON, At: now, WakeFor: DecisionWake,
	}, approvalResolvedEvent)
	if errors.Is(err, storage.ErrApprovalNotPending) {
		// Another channel answered first; report what won.
		return s.store.GetApproval(ctx, id, orgID, mode)
	}
	if err != nil {
		return storage.Approval{}, err
	}
	return write.Approval, nil
}

// DecisionWake is the wake that tells a job how its question closed: the
// answer, or that nobody answered in time. It goes to the task's await topic
// (nothing parks on the decision itself) keyed by the decision, so a repeat
// is one message. It is pure, as the storage transaction requires.
func DecisionWake(a storage.Approval) (*storage.WorkflowWake, error) {
	prompt, err := decodePrompt(a)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"decision": a.ID, "question": prompt.Headline}
	kind := agent.DecisionAnswered
	switch a.Status {
	case "approved":
		var answer shadway.AskAnswer
		if err := json.Unmarshal(a.Answer, &answer); err != nil {
			return nil, fmt.Errorf("service: decode answer %s: %w", a.ID, err)
		}
		if choice, ok := prompt.Choice(answer.ChoiceID); ok {
			payload["choice_id"] = choice.ID
			payload["choice"] = choice.Label
			if choice.Value != "" {
				payload["value"] = choice.Value
			}
		}
		if answer.Text != "" {
			payload["text"] = answer.Text
		}
		if answer.Note != "" {
			payload["note"] = answer.Note
		}
		payload["channel"] = answer.Channel
	case "expired":
		kind = agent.DecisionExpired
		payload["outcome"] = "nobody answered in time; decide with what you know or ask again if it still matters"
	default:
		return nil, nil
	}
	sig := agent.EventSignal(shadway.ExternalEvent{
		Provider: "decision", ProviderEventID: a.ID, Capability: "decision", Kind: kind,
		TaskID: a.WorkflowID, CorrelationKey: "decision:" + a.ID, Payload: payload,
	})
	body, err := json.Marshal(sig)
	if err != nil {
		return nil, fmt.Errorf("service: encode decision wake %s: %w", a.ID, err)
	}
	return &storage.WorkflowWake{
		WorkflowID: a.WorkflowID, Topic: agent.AwaitTopic(a.WorkflowID),
		IdempotencyKey: "decision:" + a.ID, Payload: body,
	}, nil
}

// DecisionExpirer closes overdue decisions and tells their jobs. Workers run
// it on a timer: nothing parks on a decision, so no workflow timeout closes
// one.
type DecisionExpirer struct {
	Store *storage.Store
}

// ExpireDecisions closes up to limit overdue decisions as of now. It reports
// how many it closed; a full batch means more may be due.
func (e DecisionExpirer) ExpireDecisions(ctx context.Context, now time.Time, limit int32) (int, error) {
	return e.Store.ExpireDueDecisions(ctx, now, limit, approvalResolvedEvent, DecisionWake)
}

func decodePrompt(a storage.Approval) (shadway.Ask, error) {
	var q shadway.Ask
	if err := json.Unmarshal(a.Prompt, &q); err != nil {
		return shadway.Ask{}, fmt.Errorf("service: decode decision prompt %s: %w", a.ID, err)
	}
	return q, nil
}

// CountPending counts what waits on a person in a workspace, by kind.
func (s *Approvals) CountPending(ctx context.Context, orgID, mode string) (storage.PendingApprovalCount, error) {
	return s.store.CountPendingApprovals(ctx, orgID, mode)
}
