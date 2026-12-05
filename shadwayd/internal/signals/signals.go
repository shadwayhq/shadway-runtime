// Package signals delivers runtime-internal occurrences to their tasks. It is
// the internal twin of the SDK's external ingress pipeline: a browser run
// completing is a Shadway-owned component finishing work for a task — not the
// outside world delivering a webhook — so its history entry is
// task_signal.received, never external_event.received, and no correlation
// lookup exists because the emitting component already knows its task.
//
// The delivery contract is simpler than ingress's for a reason: the emitter
// owns at-most-once intent (the browser runner's fenced wake_emitted_at mark),
// and both downstream effects are idempotent on the signal identity — the
// public event by its mandate-scoped dedupe key, the wake by its (task,
// message id) — so a duplicate emission collapses harmlessly without a lease
// pipeline in front of it.
package signals

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Signal is one runtime-internal occurrence for a task.
type Signal struct {
	// Source is the runtime component raising the signal ("browser"). It
	// namespaces SignalID and appears in the public event.
	Source string
	// SignalID is the occurrence's stable identity within Source — repeated
	// emissions of the same transition MUST reuse it ("<operation>:<status>").
	SignalID string
	// Capability and Kind classify the occurrence ("browser",
	// "browser.run_completed").
	Capability string
	Kind       string
	// TaskID is the task the signal concerns. Required: an internal component
	// that does not know its task has no business signaling one.
	TaskID string
	// Payload is the secret-free field set carried into the public event and
	// the task's wake signal.
	Payload map[string]any
	// Proof is the occurrence's evidence URI ("browser://run/brn_...").
	Proof string
	// OccurredAt is when the transition settled, from the caller's clock.
	OccurredAt time.Time
}

func (s Signal) validate() error {
	switch {
	case s.Source == "":
		return fmt.Errorf("signals: Signal.Source is required")
	case s.SignalID == "":
		return fmt.Errorf("signals: Signal.SignalID is required (idempotent delivery is impossible without it)")
	case s.Capability == "":
		return fmt.Errorf("signals: Signal.Capability is required")
	case s.Kind == "":
		return fmt.Errorf("signals: Signal.Kind is required")
	case s.TaskID == "":
		return fmt.Errorf("signals: Signal.TaskID is required")
	}
	return nil
}

// TaskSignalRouter appends the signal's public event to its mandate's stream
// and wakes the task's await topic. Reuses the ingress.Waker port — waking is
// the genuinely shared primitive between external and internal delivery.
type TaskSignalRouter struct {
	store *storage.Store
	waker ingress.Waker
}

// New builds the router. Both collaborators are required.
func New(store *storage.Store, waker ingress.Waker) (*TaskSignalRouter, error) {
	if store == nil {
		return nil, fmt.Errorf("signals: store is required")
	}
	if waker == nil {
		return nil, fmt.Errorf("signals: waker is required")
	}
	return &TaskSignalRouter{store: store, waker: waker}, nil
}

// Route delivers one signal: public event, then wake. Safe to repeat with the
// same SignalID; an error means neither effect is guaranteed and the caller
// should retry (its own at-most-once mark stays unset).
func (r *TaskSignalRouter) Route(ctx context.Context, sig Signal) error {
	if err := sig.validate(); err != nil {
		return err
	}
	tm, err := r.store.LoadMandateForTask(ctx, sig.TaskID)
	if err != nil {
		return fmt.Errorf("signals: resolve task %s: %w", sig.TaskID, err)
	}

	payload := sig.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	data, err := json.Marshal(gen.TaskSignalData{TaskSignal: gen.TaskSignalOccurrence{
		Source: sig.Source, Type: sig.Kind, Payload: payload, OccurredAt: sig.OccurredAt.UTC(),
	}})
	if err != nil {
		return fmt.Errorf("signals: marshal signal data: %w", err)
	}
	if err := r.store.AppendEvent(ctx, outbox.Event{
		OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID,
		Type: outbox.TypeTaskSignalReceived, Data: data, OccurredAt: sig.OccurredAt.UTC(),
		DedupeKey: "task_signal.received:" + sig.Source + ":" + sig.SignalID,
	}); err != nil {
		return fmt.Errorf("signals: append event for %s: %w", sig.TaskID, err)
	}

	// The wake reuses the agent's event-signal shape — that is the loop's wake
	// vocabulary, not the history ontology; Provider names the runtime source.
	ev := shadway.ExternalEvent{
		Provider:        sig.Source,
		ProviderEventID: sig.SignalID,
		Capability:      sig.Capability,
		Kind:            sig.Kind,
		TaskID:          sig.TaskID,
		Payload:         payload,
		Proof:           sig.Proof,
		ReceivedAt:      sig.OccurredAt,
	}
	messageID := fmt.Sprintf("signal:%d:%s%s", len(sig.Source), sig.Source, sig.SignalID)
	if err := r.waker.Wake(sig.TaskID, agent.AwaitTopic(sig.TaskID), messageID, agent.EventSignal(ev)); err != nil {
		return fmt.Errorf("signals: wake task %s: %w", sig.TaskID, err)
	}
	return nil
}
