package operation

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// EventDriver is a ModeEvent driver. It has no driven loop: the runtime advances
// it through provider webhooks (Ingest), overdue-webhook reconciliation polls
// (Observe), and control-plane pushes (OnAuthorityChanged, OnCancel). Every
// provider network call a driver needs is expressed as a Command the runtime
// executes outside any transaction (Execute), so a state mutation never makes a
// network call and a retried mutation never repeats one.
type EventDriver interface {
	Driver

	// Ingest folds one correlated provider event into operation state through a
	// CAS-fenced Mutation. It runs unleased: the event arrives via the ingress
	// tap, not a driven loop. A redelivered event is deduped by its source id when
	// the event is appended, so Ingest may be called more than once for one event
	// and must stay idempotent.
	Ingest(ctx context.Context, m *Mutation, ev shadway.ExternalEvent) error

	// Observe reconciles the operation against the provider when a webhook is
	// overdue. The runner leases the operation first, so Observe mutates through
	// the lease-fenced Handle exactly like a loop driver, and either settles or
	// schedules its own next poll before returning. The provider read happens
	// here, under the lease but outside any transaction.
	Observe(ctx context.Context, h *Handle) error

	// OnAuthorityChanged reacts to a mandate amendment or revocation by enqueuing
	// the provider commands that push the new authority onto a live interaction.
	// It only writes state and enqueues commands; the push itself is a Command.
	OnAuthorityChanged(ctx context.Context, m *Mutation, auth Authority) error

	// OnCancel reacts to a cancel request by enqueuing the provider command that
	// stops a live interaction. Like OnAuthorityChanged it enqueues, never calls.
	OnCancel(ctx context.Context, m *Mutation, reason string) error

	// Execute runs one enqueued Command against the provider, idempotently and
	// outside any transaction. A command the provider already applied (a call
	// already ended, for a stop-call) is a success, not an error.
	Execute(ctx context.Context, cmd Command) error
}

// NeedAnsweredHook is an optional capability an event driver implements to react
// when a need it raised is answered. A phone driver uses it to push the decision
// onto the live call so the agent hears the verdict. The Service calls it in the
// answering path right after the need resolves, and the reaction only enqueues a
// provider command (idempotent), never a network call.
type NeedAnsweredHook interface {
	OnNeedAnswered(ctx context.Context, m *Mutation, need storage.OperationNeed, approved bool) error
}

// ChildSettledHook is an optional capability an event driver implements to react
// when a child operation it placed mid-flight settles. A phone driver uses it to
// keep the call open until work it started finishes: while the call is live the hook
// does nothing (the invocation fold already delivered the outcome), but once the
// call has ended and the last child settles it settles the parent so the task wakes.
// The Service calls it after folding the child's outcome into its invocation, so the
// hook sees the invocation already terminal. It only mutates parent state and
// enqueues commands, never a network call.
type ChildSettledHook interface {
	OnChildSettled(ctx context.Context, m *Mutation, child storage.Operation) error
}

// Command is one provider call a driver enqueued and the runner executes. Kind
// and Payload are the driver's own vocabulary (stop_call, update_authority); the
// runner only routes the command back to the driver's Execute.
type Command struct {
	ID          string
	OperationID string
	Kind        string
	Payload     []byte
	Attempts    int
}

// Mutation is an event driver's CAS-fenced view of one operation. Unlike a loop
// driver's leased Handle, a Mutation is used off the driven path (webhook ingest,
// authority push, cancel), where no lease is held. Every write presents the
// state_version the Mutation last read; a concurrent writer that moved the row
// first yields storage.ErrVersionConflict, and the Service retries the whole
// closure against the reloaded row. Each write refreshes the cached row, so
// successive writes in one closure fence against the version they just produced.
type Mutation struct {
	store       *storage.Store
	guard       TaskGuard
	effectGuard *Guard
	clock       shadway.Clock
	op          storage.Operation
}

// Op returns the cached operation row.
func (m *Mutation) Op() storage.Operation { return m.op }

// Version returns the operation's current state version.
func (m *Mutation) Version() int64 { return m.op.StateVersion }

func (m *Mutation) fence() storage.OpFence {
	v := m.op.StateVersion
	return storage.OpFence{Version: &v}
}

// Advance applies one CAS-fenced transition and refreshes the cached row.
func (m *Mutation) Advance(ctx context.Context, a storage.OpAdvance) error {
	op, err := m.store.AdvanceOperation(ctx, m.op.ID, m.fence(), a)
	if err != nil {
		return err
	}
	m.op = op
	return nil
}

// Transition advances the operation status and optional phase, appending any
// events in the same fenced write. Passing the current status with a new phase
// records progress without a status change.
func (m *Mutation) Transition(ctx context.Context, status, phase string, events ...storage.OpEventWrite) error {
	a := storage.OpAdvance{Status: status, Events: events}
	if phase != "" {
		a.Phase = &phase
	}
	return m.Advance(ctx, a)
}

// Progress records a short summary and optional events without changing status.
func (m *Mutation) Progress(ctx context.Context, summary string, events ...storage.OpEventWrite) error {
	return m.Advance(ctx, storage.OpAdvance{ProgressSummary: &summary, Events: events})
}

// RecordFacts replaces the operation's extracted facts (the labelled, untrusted
// findings a call analysis yields) and appends any events.
func (m *Mutation) RecordFacts(ctx context.Context, facts []string, events ...storage.OpEventWrite) error {
	return m.Advance(ctx, storage.OpAdvance{Facts: facts, SetFacts: true, Events: events})
}

// ScheduleNextPoll sets when the operation should next be reconciled. An event
// driver calls it when it expects a webhook by a deadline (a call-analysis grace
// window after a call ends), so the runner polls the provider if the webhook
// never lands. It holds no lease, so it does not release one.
func (m *Mutation) ScheduleNextPoll(ctx context.Context, at time.Time) error {
	return m.Advance(ctx, storage.OpAdvance{NextPollAt: &at, SetNextPoll: true})
}

// Settle drives the operation to a terminal status, records the outcome, and
// wakes the parent, all in one fenced write. The runner's delivery sweep routes
// the wake, so a crash between settle and delivery retries delivery next pass.
func (m *Mutation) Settle(ctx context.Context, status, code, summary string, outcome []byte) error {
	return m.SettleWithEvidence(ctx, status, code, summary, outcome, nil)
}

// SettleWithEvidence is Settle for an operation that can point at what shows
// its outcome, such as a call's record and transcript. The parent job counts
// a completed operation with evidence as an observation that can settle its
// steps, as [Handle.SettleWithEvidence] does for a driven operation.
func (m *Mutation) SettleWithEvidence(ctx context.Context, status, code, summary string, outcome []byte, evidence []string) error {
	kind := wakeKindForStatus(status)
	fin := m.clock.Now().UTC()
	ev := storage.OpEventWrite{
		Kind: kind, ParentWake: true,
		Data: wakeData(m.op.ID, kind, status, code, summary),
	}
	return m.Advance(ctx, storage.OpAdvance{
		Status: status, ErrorCode: &code, ProgressSummary: &summary,
		Outcome: outcome, FinishedAt: &fin, SetNextPoll: true, NextPollAt: nil,
		EvidenceRefs: evidence, SetEvidenceRefs: len(evidence) > 0,
		Events: []storage.OpEventWrite{ev},
	})
}

// AnswerNeed resolves a pending need and resumes the operation to running, under
// the CAS fence, refreshing the cached row. It carries the store's ErrNeedNotPending
// through unchanged so the service can treat an already-resolved need as an
// idempotent no-op rather than a failure.
func (m *Mutation) AnswerNeed(ctx context.Context, a storage.AnswerNeed) error {
	op, _, err := m.store.AnswerOperationNeed(ctx, m.op.ID, m.fence(), a)
	if err != nil {
		return err
	}
	m.op = op
	return nil
}

// Authority consults the task guard for the live authority to act under. With no
// guard wired it falls back to the claim-time snapshot, which reports runnable.
func (m *Mutation) Authority(ctx context.Context) (Authority, error) {
	if m.guard == nil {
		return Authority{Runnable: true, Prohibitions: m.op.Prohibitions, MaxSpendMinor: m.op.MaxSpendMinor}, nil
	}
	return m.guard.Check(ctx, m.op.TaskID)
}

// EnqueueCommand records a provider command for the runner to execute. The id is
// deterministic (operation:kind:seq), so a re-run under a closure retry enqueues
// nothing new. Enqueue is a separate idempotent insert, not part of the CAS
// write, so repeating it is safe.
func (m *Mutation) EnqueueCommand(ctx context.Context, kind string, seq int, payload []byte) error {
	id := commandID(m.op.ID, kind, seq)
	if _, _, err := m.store.EnqueueOperationCommand(ctx, id, m.op.ID, kind, payload); err != nil {
		return err
	}
	return nil
}

// EnqueueCommandWithID records a provider command under a caller-chosen
// deterministic id, for a command whose natural dedupe key is not a per-operation
// sequence but a specific entity (the need it delivers, say). Enqueue is idempotent
// on the id, so re-running the enclosing mutation enqueues nothing new.
func (m *Mutation) EnqueueCommandWithID(ctx context.Context, id, kind string, payload []byte) error {
	if _, _, err := m.store.EnqueueOperationCommand(ctx, id, m.op.ID, kind, payload); err != nil {
		return err
	}
	return nil
}

// SupersedeCommands retires this operation's older pending commands of a kind,
// keeping the one at keepSeq. A fresh authority push obsoletes a stale
// update-authority still waiting to send.
func (m *Mutation) SupersedeCommands(ctx context.Context, kind string, keepSeq int) error {
	return m.store.SupersedePendingOperationCommands(ctx, m.op.ID, kind, commandID(m.op.ID, kind, keepSeq))
}

// commandID is the deterministic outbox id for a provider command.
func commandID(operationID, kind string, seq int) string {
	return fmt.Sprintf("%s:%s:%d", operationID, kind, seq)
}
