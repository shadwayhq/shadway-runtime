package execution

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Execution events are the public projection of the effect-intent machine: an
// admitted effect starts, a refused one fails before it runs, and a settled one
// completes or fails. They are emitted in the same transaction as the intent
// transition (see storage.AdmitEffectIntent / MarkEffectIntentResolved), so an
// intent never changes state without its event and an event never appears
// without the state it reports.

// startedEventFactory announces a freshly admitted effect. The admission inserts
// either a claimed intent (the effect started) or an abandoned one (a pre-effect
// denial — a failure the mandate should see, not silence). The factory keys the
// event on the operation id so a replayed admission never re-announces.
func startedEventFactory(mandateID, action string) storage.IntentEventFactory {
	return func(intent storage.EffectIntent) (outbox.Event, bool, error) {
		switch intent.State {
		case storage.IntentClaimed:
			data, err := executionData(action, intent.OperationID, gen.CapabilityExecutionStatusStarted,
				intent.CreatedAt, intent.CreatedAt, "")
			if err != nil {
				return outbox.Event{}, false, err
			}
			return executionEvent(mandateID, intent, outbox.TypeCapabilityExecutionStarted, data, intent.CreatedAt), true, nil
		case storage.IntentAbandoned:
			data, err := executionData(action, intent.OperationID, gen.CapabilityExecutionStatusFailed,
				intent.CreatedAt, intent.CreatedAt, intent.ErrorCode)
			if err != nil {
				return outbox.Event{}, false, err
			}
			return executionEvent(mandateID, intent, outbox.TypeCapabilityExecutionFailed, data, intent.CreatedAt), true, nil
		default:
			return outbox.Event{}, false, nil
		}
	}
}

// resolvedEventFactory announces a settled effect: completed when it succeeded,
// failed when the provider definitively refused it. Its duration spans the
// intent's admission to its resolution.
func resolvedEventFactory(mandateID, action string) storage.IntentEventFactory {
	return func(intent storage.EffectIntent) (outbox.Event, bool, error) {
		status := gen.CapabilityExecutionStatusCompleted
		evType := outbox.TypeCapabilityExecutionCompleted
		if intent.ErrorCode != "" {
			status = gen.CapabilityExecutionStatusFailed
			evType = outbox.TypeCapabilityExecutionFailed
		}
		data, err := executionData(action, intent.OperationID, status,
			intent.CreatedAt, intent.UpdatedAt, intent.ErrorCode)
		if err != nil {
			return outbox.Event{}, false, err
		}
		return executionEvent(mandateID, intent, evType, data, intent.UpdatedAt), true, nil
	}
}

// executionEvent assembles the outbox event with the base fields the intent
// carries. The dedupe key is the event type and the operation id, so each of the
// three lifecycle events for one operation appends exactly once.
func executionEvent(mandateID string, intent storage.EffectIntent, evType outbox.Type, data json.RawMessage, occurredAt time.Time) outbox.Event {
	return outbox.Event{
		OrgID: intent.OrgID, Mode: intent.Mode, MandateID: mandateID,
		Type: evType, Data: data, OccurredAt: occurredAt.UTC(),
		DedupeKey: string(evType) + ":" + intent.OperationID,
	}
}

// executionData renders the CapabilityExecution payload the contract's execution
// events carry. A started execution has no completion, duration, or error; a
// settled one carries all three (the error only when it failed).
func executionData(action, execID string, status gen.CapabilityExecutionStatus, startedAt, completedAt time.Time, code string) (json.RawMessage, error) {
	exec := gen.CapabilityExecution{
		Id:         execID,
		Capability: action,
		Status:     status,
		StartedAt:  startedAt.UTC(),
	}
	if status != gen.CapabilityExecutionStatusStarted {
		completed := completedAt.UTC()
		exec.CompletedAt = &completed
		ms := completedAt.Sub(startedAt).Milliseconds()
		exec.DurationMs = &ms
	}
	if status == gen.CapabilityExecutionStatusFailed {
		exec.Error = &gen.CapabilityExecutionError{
			Code: code, Message: failureMessage(code), Retryable: retryableCode(code),
		}
	}
	data, err := json.Marshal(gen.CapabilityExecutionEventData{Execution: exec})
	if err != nil {
		return nil, fmt.Errorf("execution: marshal execution event data: %w", err)
	}
	return data, nil
}

// failureMessage gives a stable, human-readable reason for a failure code. The
// code stays the machine-matchable field; the message reads it back in plain
// words for a person scanning the event stream.
// The message is what a person reads when Shadway reports the failure, so a
// refusal they can act on says what to do.
func failureMessage(code string) string {
	switch code {
	case "":
		return "capability execution failed"
	case "recipient_not_permitted":
		return "The Free plan can't contact people outside the workspace, except addresses verified in Settings, Recipients. Upgrade to contact anyone."
	case "payment_required":
		return "The workspace's balance is used up. Add funds in Settings, Billing to continue."
	case "quota_exceeded":
		return "The workspace has used this period's allowance for this."
	case "capability_not_enabled":
		return "This workspace doesn't have this turned on."
	case "temporarily_unavailable":
		return "This isn't available right now. Shadway will try again."
	case "outside_calling_hours":
		return "The workspace's calling hours don't allow a call to this number right now."
	default:
		return "capability execution failed: " + code
	}
}

// retryableCode reports whether a failure is worth trying again. A denial that
// may clear on its own (a suspended add-on, a rate limit) is retryable; a
// definitive refusal or a missing entitlement is not.
func retryableCode(code string) bool {
	switch code {
	case "temporarily_unavailable", "rate_limited":
		return true
	default:
		return false
	}
}
