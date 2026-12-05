package runtimeadapt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Asker records a job's questions as decisions: approvals of kind decision,
// so routing, escalation, notification and the event stream treat them like
// any other request a person owes a job.
type Asker struct {
	store *storage.Store
}

var _ agent.Asker = (*Asker)(nil)

// NewAsker binds decisions to durable storage.
func NewAsker(store *storage.Store) *Asker { return &Asker{store: store} }

// decisionAction is the action column of a decision. A decision has no
// action to approve; the column records what it is, for audit and the
// approval views that read it.
var decisionAction = json.RawMessage(`{"capability":"decision","arguments":{},"consequence":""}`)

// Ask records req and returns the decision id. The step key is the
// notification key, so a replayed step returns the decision it already made.
// Tenant scope comes from the task inside storage, never from the request.
func (a *Asker) Ask(ctx context.Context, req agent.AskRequest) (string, error) {
	q := req.Ask.Normalize()
	if err := q.Validate(); err != nil {
		return "", &agent.AskRefusedError{Reason: err.Error()}
	}
	prompt, err := json.Marshal(q)
	if err != nil {
		return "", fmt.Errorf("runtimeadapt: encode decision prompt: %w", err)
	}
	digest := sha256.Sum256(prompt)
	row, _, err := a.store.CreateApproval(ctx, storage.NewApproval{
		ID:           ids.New("apr"),
		TaskID:       req.TaskID,
		Kind:         storage.ApprovalKindDecision,
		Question:     q.Headline,
		Prompt:       prompt,
		Action:       decisionAction,
		ActionDigest: hex.EncodeToString(digest[:]),
		WorkflowID:   req.TaskID,
		// Nothing parks on a decision, so its topic is its own key; that keeps
		// one open request per topic meaning one per ask.
		ResumeTopic:     req.Key,
		RequestedAt:     req.RequestedAt,
		ExpiresAt:       req.ExpiresAt,
		Metadata:        []byte(`{"kind":"decision"}`),
		NotificationKey: req.Key,
		EventFor:        approvalRequestedEvent,
		Route:           req.Route,
	})
	switch {
	case errors.Is(err, storage.ErrTooManyDecisions):
		return "", &agent.AskRefusedError{Reason: fmt.Sprintf(
			"this job already has %d unanswered questions; wait for an answer or decide this one yourself", storage.MaxOpenDecisions)}
	case errors.Is(err, storage.ErrMandateTerminal):
		return "", &agent.AskRefusedError{Reason: "the job has ended"}
	case err != nil:
		return "", fmt.Errorf("runtimeadapt: record decision: %w", err)
	}
	return row.ID, nil
}
