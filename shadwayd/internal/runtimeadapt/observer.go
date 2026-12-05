package runtimeadapt

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandateview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Observer is the runtime's agent.WakeObserver. It turns the loop's lifecycle —
// a wake starting, a park to wait, a terminal finish — into the mandate's public
// status and the mandate.status_changed event that announces each move, written
// together in one transaction so the status a reader sees and the event that
// reported it can never disagree.
//
// It reports the planner-driven lifecycle only. A gateway-forced pause for human
// approval is surfaced by the Notifier that raises the approval, not here, so the
// two never race to describe the same moment.
type Observer struct {
	db    *storage.Store
	clock shadway.Clock
}

var _ agent.WakeObserver = (*Observer)(nil)

// NewObserver binds the runtime's WakeObserver port to a storage.Store and the
// injected clock (every event's occurrence time comes from the clock, never an
// ambient reading, so the time-travel suites can drive it).
func NewObserver(db *storage.Store, clock shadway.Clock) *Observer {
	return &Observer{db: db, clock: clock}
}

// Observe implements agent.WakeObserver. It derives the public status the wake
// event implies, and — if that status differs from the mandate's current one —
// projects the move and appends the paired event.
//
// It runs inside a DBOS step and must be idempotent. Idempotency comes from reading
// the current status first and doing nothing when it already matches the target: a
// step that committed its move and then crashed before the runtime recorded the
// step re-runs here, sees the move already landed, and returns without a second
// write. A genuine repeat transition (a mandate that cycles working → waiting →
// working) is not suppressed, because its target genuinely differs from the current
// status each time; the store's per-mandate change ordinal keeps those events'
// dedupe keys distinct.
func (o *Observer) Observe(ctx context.Context, taskID string, ev agent.WakeEvent) error {
	if ev.Kind == agent.WakeProgress {
		return o.observeProgress(ctx, taskID, ev)
	}
	next, ok := ontology.DeriveWakeStatus(ev)
	if !ok {
		return nil // an event with no status meaning
	}

	ref, err := o.db.TaskRef(ctx, taskID)
	if err != nil {
		return err
	}
	head, err := o.db.GetMandate(ctx, ref.MandateID, ref.OrgID, ref.Mode)
	if err != nil {
		return err
	}
	previous := gen.MandateStatus(head.Status)
	if previous == next {
		return nil // already there; nothing to project and nothing to announce
	}

	view, err := mandateview.Project(head)
	if err != nil {
		return fmt.Errorf("runtimeadapt: project mandate %s: %w", ref.MandateID, err)
	}
	// What the run is waiting for is derived from the park kind, never from
	// anything the model wrote — the model's note is private scratch state. The
	// summary is set only on a terminal event (a runtime-authored outcome); a park
	// keeps the last progress the person saw.
	waitingOn := waitingOnFor(ev)
	summary := ev.Summary
	// The event announces the post-move state, so the projected view carries the
	// target status and the reason it is waiting, not the head's pre-move values.
	view.Status = next
	view.CurrentState.WaitingOn = strOrNil(waitingOn)
	if summary != "" {
		view.CurrentState.Summary = summary
	}

	data, err := json.Marshal(gen.MandateStatusChangedData{Mandate: view, PreviousStatus: previous})
	if err != nil {
		return fmt.Errorf("runtimeadapt: marshal status_changed for %s: %w", ref.MandateID, err)
	}

	// DedupeKey is intentionally left empty: ProjectMandateStatus assigns it from
	// the change ordinal it allocates inside the same transaction, the only value
	// that is both unique per transition and stable under this step's retries.
	event := outbox.Event{
		OrgID:      ref.OrgID,
		Mode:       ref.Mode,
		MandateID:  ref.MandateID,
		Type:       outbox.TypeMandateStatusChanged,
		Data:       data,
		OccurredAt: o.clock.Now().UTC(),
	}
	return o.db.ProjectMandateStatus(ctx, ref.MandateID,
		storage.StatusUpdate{Status: string(next), Summary: summary, WaitingOn: waitingOn}, event)
}

// observeProgress projects progress onto the mandate's summary without moving its
// status, and announces it as mandate.progress — its own type, because a
// status_changed that changed nothing would be a lie readers have to
// special-case. The summary is DERIVED from the action that executed
// ("Sent an email to X"), never from anything the model narrated: an action that
// did not run cannot appear here. Idempotent the same way a status move is — a
// summary that already IS the current one is neither written nor announced.
func (o *Observer) observeProgress(ctx context.Context, taskID string, ev agent.WakeEvent) error {
	if ev.Action == nil {
		return nil // progress reports an executed action; nothing to say without one
	}
	summary := describeProgress(*ev.Action, ev.Result)
	if summary == "" {
		return nil
	}
	ref, err := o.db.TaskRef(ctx, taskID)
	if err != nil {
		return err
	}
	head, err := o.db.GetMandate(ctx, ref.MandateID, ref.OrgID, ref.Mode)
	if err != nil {
		return err
	}
	if head.CurrentSummary == summary {
		return nil
	}
	view, err := mandateview.Project(head)
	if err != nil {
		return fmt.Errorf("runtimeadapt: project mandate %s: %w", ref.MandateID, err)
	}
	view.CurrentState.Summary = summary
	data, err := json.Marshal(gen.MandateEventData{Mandate: view})
	if err != nil {
		return fmt.Errorf("runtimeadapt: marshal progress for %s: %w", ref.MandateID, err)
	}
	event := outbox.Event{
		OrgID:      ref.OrgID,
		Mode:       ref.Mode,
		MandateID:  ref.MandateID,
		Type:       outbox.TypeMandateProgress,
		Data:       data,
		OccurredAt: o.clock.Now().UTC(),
	}
	waitingOn := ""
	if head.WaitingOn != nil {
		waitingOn = *head.WaitingOn
	}
	return o.db.ProjectMandateStatus(ctx, ref.MandateID,
		storage.StatusUpdate{Status: head.Status, Summary: summary, WaitingOn: waitingOn}, event)
}

// waitingOnFor names what a parked loop is waiting for, in the public "waiting_on"
// vocabulary, when the model left no note of its own. It is set only for a park;
// every other transition clears it.
func waitingOnFor(ev agent.WakeEvent) string {
	if ev.Kind != agent.WakeParked {
		return ""
	}
	switch ev.Park {
	case agent.ParkSleep:
		return "a scheduled time"
	case agent.ParkAwait:
		// When the park is bound to a continuation, name who the reply is from,
		// derived from the outbound receipt — never a model note.
		if ev.Continuation != nil && ev.Continuation.Recipient != "" {
			return "a reply from " + ev.Continuation.Recipient
		}
		return "an external event"
	case agent.ParkInput:
		return "a person's input"
	case agent.ParkAdmission:
		return "a rate limit to clear"
	}
	return ""
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
