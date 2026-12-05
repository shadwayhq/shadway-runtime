// Package approvalview owns the one public projection of a stored approval.
// Keeping this mapping in one place ensures reads and outbox events expose the
// same secret-free shape.
package approvalview

import (
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Project converts the storage read model into the public API representation.
// Internal workflow routing, notification keys, and encrypted inputs are
// deliberately absent from the result.
func Project(approval storage.Approval) (gen.Approval, error) {
	var action gen.ProposedAction
	if err := json.Unmarshal(approval.Action, &action); err != nil {
		return gen.Approval{}, fmt.Errorf(
			"approvalview: decode action for %s: %w",
			approval.ID,
			err,
		)
	}

	metadata := gen.Metadata{}
	if len(approval.Metadata) > 0 {
		if err := json.Unmarshal(approval.Metadata, &metadata); err != nil {
			return gen.Approval{}, fmt.Errorf(
				"approvalview: decode metadata for %s: %w",
				approval.ID,
				err,
			)
		}
	}

	var decision *gen.ApprovalDecision
	if len(approval.Decision) > 0 {
		decision = new(gen.ApprovalDecision)
		if err := json.Unmarshal(approval.Decision, decision); err != nil {
			return gen.Approval{}, fmt.Errorf(
				"approvalview: decode decision for %s: %w",
				approval.ID,
				err,
			)
		}
	}

	choices, err := projectChoices(metadata)
	if err != nil {
		return gen.Approval{}, fmt.Errorf("approvalview: decode choices for %s: %w", approval.ID, err)
	}
	var prompt *gen.DecisionPrompt
	if len(approval.Prompt) > 0 {
		prompt = new(gen.DecisionPrompt)
		if err := json.Unmarshal(approval.Prompt, prompt); err != nil {
			return gen.Approval{}, fmt.Errorf("approvalview: decode prompt for %s: %w", approval.ID, err)
		}
	}
	var answer *gen.DecisionAnswer
	if len(approval.Answer) > 0 {
		answer = new(gen.DecisionAnswer)
		if err := json.Unmarshal(approval.Answer, answer); err != nil {
			return gen.Approval{}, fmt.Errorf("approvalview: decode answer for %s: %w", approval.ID, err)
		}
	}
	var title *string
	if approval.MandateTitle != "" {
		title = &approval.MandateTitle
	}
	kind := approval.Kind
	if kind == "" {
		kind = storage.ApprovalKindAction
	}

	assignees, route := projectRoute(approval.Route)
	expiresAt := gen.NullableTimestamp(approval.ExpiresAt)
	return gen.Approval{
		Id:           approval.ID,
		Object:       gen.ApprovalObjectApproval,
		Kind:         gen.ApprovalKind(kind),
		Mandate:      approval.MandateID,
		MandateTitle: title,
		Prompt:       prompt,
		Answer:       answer,
		Status:       gen.ApprovalStatus(approval.Status),
		Question:     approval.Question,
		Action:       action,
		RequestedAt:  approval.RequestedAt,
		ExpiresAt:    &expiresAt,
		Decision:     decision,
		Assignees:    assignees,
		Route:        route,
		Choices:      choices,
		Livemode:     approval.Mode == "live",
		Metadata:     metadata,
	}, nil
}

// projectChoices reads the answers a job offered for its question. The job
// wrote them as JSON into the request's metadata when it asked.
func projectChoices(metadata gen.Metadata) (*[]gen.ApprovalChoice, error) {
	raw := metadata["input_choices"]
	if raw == "" {
		return nil, nil
	}
	var stored []struct {
		Label     string `json:"label"`
		Detail    string `json:"detail"`
		Suggested bool   `json:"suggested"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return nil, nil
	}
	out := make([]gen.ApprovalChoice, len(stored))
	for i, c := range stored {
		out[i] = gen.ApprovalChoice{Label: c.Label}
		if c.Detail != "" {
			out[i].Detail = &c.Detail
		}
		if c.Suggested {
			out[i].Suggested = &c.Suggested
		}
	}
	return &out, nil
}

// projectRoute renders who may decide a routed approval now, and the route it
// was raised under. An unrouted approval has no assignees and no route.
func projectRoute(rec *storage.ApprovalRouteRecord) ([]gen.ApprovalAssignee, *gen.ApprovalRouteState) {
	if rec == nil {
		return []gen.ApprovalAssignee{}, nil
	}
	r := rec.Route
	assignees := []gen.ApprovalAssignee{ontology.AssigneeView(r.Assignee)}
	state := &gen.ApprovalRouteState{
		Assignee:  ontology.AssigneeView(r.Assignee),
		OnTimeout: gen.ApprovalRouteStateOnTimeout(ontology.OnTimeoutName(r.OnTimeout)),
	}
	if r.Tier != "" {
		tier := gen.ConsequenceTier(r.Tier)
		state.Tier = &tier
	}
	if r.Backup != nil {
		backup := ontology.AssigneeView(*r.Backup)
		state.Backup = &backup
		if rec.Escalated() {
			assignees = append(assignees, backup)
		}
	}
	if rec.NotifyAt != nil {
		at := gen.NullableTimestamp(*rec.NotifyAt)
		state.EscalatesAt = &at
	}
	if rec.EscalatedAt != nil {
		at := gen.NullableTimestamp(*rec.EscalatedAt)
		state.EscalatedAt = &at
	}
	if r.Fallback != "" {
		fallback := r.Fallback
		state.Fallback = &fallback
	}
	return assignees, state
}
