package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ledger"
)

// A decision is a question a job asks a person while it keeps working. The
// loop records it through the [Asker] and opens a [ContinuationDecision] wait
// keyed on the decision id. Nothing parks: the job goes on with whatever does
// not depend on the answer, and waits on the decision only when it has nothing
// else to do. The answer arrives on the task-stable [AwaitTopic], which DBOS
// buffers while the job is busy, so an answer is never missed.

// DefaultDecisionWait is how long a question stays open when neither the
// question nor its approval route says otherwise. Longer than an approval's
// wait because the job is not stopped while it stands.
const DefaultDecisionWait = 72 * time.Hour

// Wake kinds an answered or unanswered decision arrives as. They are a wire
// contract with the runtime that resolves decisions.
const (
	DecisionAnswered = "decision.answered"
	DecisionExpired  = "decision.expired"
)

// Asker records a decision for a person and returns its id. It must be
// idempotent on AskRequest.Key, since a replayed step asks again. A refusal
// the job should hear about (too many open questions, an invalid question) is
// an [*AskRefusedError]; any other error is infrastructure and retried.
type Asker interface {
	Ask(ctx context.Context, req AskRequest) (string, error)
}

// AskRequest is one question to record.
type AskRequest struct {
	TaskID string
	// Key is the deterministic identity of this ask: same task, wake and
	// position, same key, so a replay finds the question it already asked.
	Key string
	Ask shadway.Ask
	// Route is the mandate's route for an unclassified request, when it has
	// one: who is asked first, who next, and when.
	Route       *shadway.ApprovalRoute
	RequestedAt time.Time
	ExpiresAt   time.Time
}

// AskRefusedError is a question the runtime would not put to a person. The
// loop records the reason for the planner instead of failing the run.
type AskRefusedError struct {
	Reason string
}

func (e *AskRefusedError) Error() string { return "ask refused: " + e.Reason }

// askOutcome is the durable result of one ask step. A refusal is a result,
// not a step error, so DBOS records it once instead of retrying it.
type askOutcome struct {
	ID      string `json:"id,omitempty"`
	Refused string `json:"refused,omitempty"`
}

// decisionCorrelation is the key an answer carries to satisfy its wait.
func decisionCorrelation(id string) string { return "decision:" + id }

// ask records each question in a plan and opens a wait for its answer. A
// question the job already has open (same headline) is not asked twice. It
// reports how many questions were newly put to a person.
func (a *Agent) ask(ctx dbos.Context, task Task, state *State, asks []shadway.Ask, wake int) (int, error) {
	asked := 0
	for i, raw := range asks {
		q := raw.Normalize()
		if open := openDecisionFor(state, q.Headline); open != nil {
			if err := a.recordAskNote(ctx, task, state, wake, i, "decision_duplicate",
				fmt.Sprintf("already asked and waiting: %s (%s)", q.Headline, open.ID)); err != nil {
				return asked, err
			}
			continue
		}
		if a.deps.Asker == nil {
			if err := a.recordAskNote(ctx, task, state, wake, i, "decision_refused",
				"this runtime cannot ask a person; decide with what you know or finish"); err != nil {
				return asked, err
			}
			continue
		}
		// Emailing someone outside the workspace is an effect in the world, so
		// only a job already allowed to send email may ask outside.
		if q.To != nil && !canEmail(task) {
			if err := a.recordAskNote(ctx, task, state, wake, i, "decision_refused",
				"this job can't email people outside the workspace; ask the workspace's people instead"); err != nil {
				return asked, err
			}
			continue
		}
		now, err := a.clockNow(ctx)
		if err != nil {
			return asked, fmt.Errorf("agent: read ask clock: %w", err)
		}
		req := AskRequest{
			TaskID: task.ID, Key: askKey(task.ID, wake, i), Ask: q, RequestedAt: now,
		}
		wait := DefaultDecisionWait
		// A question to an outside person is theirs to answer; the workspace's
		// route names its own people.
		if route, ok := task.Mandate.Approvals.RouteFor(shadway.ConsequenceNone); ok && q.To == nil {
			req.Route = &route
			wait = route.TimeoutOr(DefaultDecisionWait)
		}
		req.ExpiresAt = now.Add(wait)
		due := q.DueAt
		if due.IsZero() && q.DueIn > 0 {
			due = now.Add(q.DueIn)
		}
		if due.After(now) && due.Before(req.ExpiresAt) {
			req.ExpiresAt = due
		}
		req.Ask.DueAt, req.Ask.DueIn = req.ExpiresAt, 0
		out, err := dbos.RunAsStep(ctx, func(c context.Context) (askOutcome, error) {
			if err := q.Validate(); err != nil {
				return askOutcome{Refused: err.Error()}, nil
			}
			id, err := a.deps.Asker.Ask(c, req)
			var refused *AskRefusedError
			if errors.As(err, &refused) {
				return askOutcome{Refused: refused.Reason}, nil
			}
			return askOutcome{ID: id}, err
		})
		if err != nil {
			return asked, fmt.Errorf("agent: ask %q: %w", q.Headline, err)
		}
		if out.Refused != "" {
			if err := a.recordAskNote(ctx, task, state, wake, i, "decision_refused", out.Refused); err != nil {
				return asked, err
			}
			continue
		}
		state.Continuations = append(state.Continuations, Continuation{
			ID:          continuationID(task.ID, wake, askContinuationIndex, i),
			CausedBy:    req.Key,
			Kind:        ContinuationDecision,
			Correlation: decisionCorrelation(out.ID),
			DecisionID:  out.ID,
			Subject:     q.Headline,
			Recipient:   "a person in the workspace",
			OpenedAt:    now,
			Status:      ContinuationOpen,
		})
		if err := a.recordAskNote(ctx, task, state, wake, i, "decision_asked",
			fmt.Sprintf("asked: %s (%s). Keep working on what does not depend on the answer; wait on it when nothing else is left.", q.Headline, out.ID)); err != nil {
			return asked, err
		}
		asked++
	}
	return asked, nil
}

// askContinuationIndex keeps decision waits apart from action waits in
// [continuationID], whose index is otherwise an action's position.
const askContinuationIndex = -1

func askKey(taskID string, wake, i int) string {
	return fmt.Sprintf("ask:%d:%s:%d:%d", len(taskID), taskID, wake, i)
}

func (a *Agent) recordAskNote(ctx dbos.Context, task Task, state *State, wake, i int, code, detail string) error {
	return a.recordAndSave(ctx, task.ID, state, Event{
		ID:   eventOperationID(task.ID, wake, fmt.Sprintf("%s_%d", code, i)),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: code, Detail: detail},
		Note: detail,
	})
}

// openDecisionFor returns the open decision wait asking headline, or nil.
func openDecisionFor(state *State, headline string) *Continuation {
	for i := range state.Continuations {
		c := &state.Continuations[i]
		if c.Kind == ContinuationDecision && c.Status == ContinuationOpen && c.Subject == headline {
			return c
		}
	}
	return nil
}

// satisfyDecisions closes the decision wait a signal answers, whether or not
// the current park was bound to it: an answer is an answer even when it lands
// while the job waits on something else.
func satisfyDecisions(state *State, sig Signal) {
	for i := range state.Continuations {
		c := &state.Continuations[i]
		if c.Kind == ContinuationDecision && c.Status == ContinuationOpen && signalSatisfiesDecision(sig, c.DecisionID) {
			c.Status = ContinuationSatisfied
			c.SatisfiedBy = c.DecisionID
		}
	}
}

// signalSatisfiesDecision reports whether sig answers (or expires) decision id.
func signalSatisfiesDecision(sig Signal, id string) bool {
	if id == "" {
		return false
	}
	switch kind, _ := sig.Data["kind"].(string); kind {
	case DecisionAnswered, DecisionExpired:
	default:
		return false
	}
	payload, ok := sig.Data["payload"].(map[string]any)
	if !ok {
		return false
	}
	got, _ := payload["decision"].(string)
	return got == id
}

// canEmail reports whether the task holds a capability that sends email.
func canEmail(task Task) bool {
	for _, g := range task.Grants {
		ns, _, _ := strings.Cut(g.Capability, ".")
		if ns == "email" || ns == "mailbox" {
			return true
		}
	}
	return false
}
