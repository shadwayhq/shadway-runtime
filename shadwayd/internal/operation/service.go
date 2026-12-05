package operation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Service is the read-and-control surface over operations for the parent loop and
// the control plane. It never drives an operation: driving belongs to the runner
// and the drivers. Service reads bounded snapshots for the compiler, lists a
// mandate's operations for the public API, cancels, pauses and resumes, and is
// the entry point for the two off-loop event-driver paths: folding a correlated
// provider event into state (Ingest) and pushing a changed mandate authority onto
// live interactions (AuthorityChanged). Those paths mutate through a CAS-fenced
// Mutation, retried on a version conflict, because no lease is held off the loop.
type Service struct {
	store        *storage.Store
	guard        TaskGuard
	effectGuard  *Guard
	clock        shadway.Clock
	eventDrivers map[string]EventDriver
	maxRetries   int
	logger       *slog.Logger
	// invocationKick wakes the invocation runner when a resolved need frees a parked
	// invocation to resume; commandKick wakes the command dispatcher when a denied or
	// lapsed need's outcome must be delivered into a live call. Both optional: nil
	// leaves the work to the runners' recovery sweeps, which still pick it up.
	invocationKick func()
	commandKick    func()
}

// ServiceOption configures the control surface's event-driver capabilities. A
// read-only reader (the parent loop's snapshot port) needs none of them; the
// ingress tap and the control plane wire a clock, a guard, and the drivers.
type ServiceOption func(*Service)

// WithClock sets the clock event-driver mutations stamp finish times with.
func WithClock(c shadway.Clock) ServiceOption { return func(s *Service) { s.clock = c } }

// WithGuard sets the live authority guard event-driver mutations act under.
func WithGuard(g TaskGuard) ServiceOption { return func(s *Service) { s.guard = g } }

// WithEffectGuard sets the deterministic effect guard the off-loop guarded paths
// (a mid-call commitment gate) evaluate proposed effects against.
func WithEffectGuard(g *Guard) ServiceOption { return func(s *Service) { s.effectGuard = g } }

// WithLogger sets the logger for best-effort control-path failures.
func WithLogger(l *slog.Logger) ServiceOption { return func(s *Service) { s.logger = l } }

// WithInvocationKick wires the invocation runner's wake so a resolved need resumes
// its parked invocation at once rather than on the next recovery sweep.
func WithInvocationKick(kick func()) ServiceOption {
	return func(s *Service) { s.invocationKick = kick }
}

// WithCommandKick wires the command dispatcher's wake so a denied or lapsed need's
// outcome reaches the live call at once rather than on the next recovery sweep.
func WithCommandKick(kick func()) ServiceOption {
	return func(s *Service) { s.commandKick = kick }
}

// WithEventDrivers registers the event drivers the ingest, cancel, and authority
// paths dispatch to, keyed by operation kind.
func WithEventDrivers(drivers ...EventDriver) ServiceOption {
	return func(s *Service) {
		for _, d := range drivers {
			s.eventDrivers[d.Kind()] = d
		}
	}
}

// NewService builds the service over the operation store. With no options it is a
// pure reader; the event-driver options make it the ingest and control surface.
func NewService(store *storage.Store, opts ...ServiceOption) *Service {
	s := &Service{
		store: store, clock: systemClock{}, eventDrivers: map[string]EventDriver{},
		maxRetries: 4, logger: slog.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Compile-time proof the service is the agent loop's operation reader.
var _ agent.OperationReader = (*Service)(nil)

// Get reads one operation by its public id.
func (s *Service) Get(ctx context.Context, id string) (storage.Operation, error) {
	return s.store.GetOperation(ctx, id)
}

// ListByMandate lists a mandate's operations, newest first.
func (s *Service) ListByMandate(ctx context.Context, mandateID string) ([]storage.Operation, error) {
	return s.store.ListOperationsByMandate(ctx, mandateID)
}

// Snapshots returns a bounded summary of each named operation in one batched
// read. An id the store no longer knows is omitted rather than erroring, so a
// snapshot of an already-reaped operation degrades to absence.
func (s *Service) Snapshots(ctx context.Context, ids []string) ([]agent.OperationSnapshot, error) {
	out := make([]agent.OperationSnapshot, 0, len(ids))
	for _, id := range ids {
		op, err := s.store.GetOperation(ctx, id)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		snap := snapshotOf(op)
		if op.Status == storage.OpWaitingInput || op.Status == storage.OpWaitingApproval {
			needs, err := s.store.ListPendingOperationNeeds(ctx, op.ID)
			if err != nil {
				return nil, err
			}
			snap.Needs = needsSnapshot(needs)
		}
		out = append(out, snap)
	}
	return out, nil
}

// Ingest folds one correlated provider event into its operation through the
// registered event driver. It is the ingress tap's entry point: an event whose
// correlation resolved to an open operation lands here. An operation the store no
// longer knows, one with no event driver (a loop-driven kind), or one already
// terminal is a no-op, not an error: a late webhook for a finished call must not
// fail the ingress pipeline. The driver stays responsible for tolerating a
// redelivery, which the event append also dedupes by source id.
func (s *Service) Ingest(ctx context.Context, operationID string, ev shadway.ExternalEvent) error {
	op, err := s.store.GetOperation(ctx, operationID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	driver, ok := s.eventDrivers[op.Kind]
	if !ok || storage.OperationTerminal(op.Status) {
		return nil
	}
	return s.mutate(ctx, operationID, func(m *Mutation) error {
		return driver.Ingest(ctx, m, ev)
	})
}

// AuthorityChanged pushes a mandate's current authority onto its open event-mode
// operations. A mandate amendment or revocation calls it; each affected driver
// enqueues the provider command that carries the new authority to a live
// interaction. Loop-driven operations refresh authority on their own before each
// effect, so they are left to the guard. Best-effort per operation: one failure
// does not abandon the rest, and the poll path is the backstop.
func (s *Service) AuthorityChanged(ctx context.Context, mandateID string, auth Authority) error {
	ops, err := s.store.ListOperationsByMandate(ctx, mandateID)
	if err != nil {
		return err
	}
	for _, op := range ops {
		driver, ok := s.eventDrivers[op.Kind]
		if !ok || storage.OperationTerminal(op.Status) {
			continue
		}
		if err := s.mutate(ctx, op.ID, func(m *Mutation) error {
			return driver.OnAuthorityChanged(ctx, m, auth)
		}); err != nil {
			s.logger.Error("operation: push authority change", "operation", op.ID, "error", err)
		}
	}
	return nil
}

// CancelAll requests cancellation of every open operation the task owns and, for
// each event-mode operation, enqueues its driver's stop command so a live
// interaction ends promptly rather than waiting for a poll. It is best-effort and
// idempotent: the run is ending regardless, a loop driver stops at its next
// Stopped check, and the stop command's deterministic id makes a repeat a no-op.
func (s *Service) CancelAll(ctx context.Context, taskID, reason string) error {
	ids, err := s.store.CancelOperationsByTask(ctx, taskID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		op, err := s.store.GetOperation(ctx, id)
		if err != nil {
			s.logger.Error("operation: load canceled operation", "operation", id, "error", err)
			continue
		}
		s.pushCancel(ctx, op, reason)
	}
	return nil
}

// Cancel requests cancellation of one operation and, for an event-mode operation,
// enqueues its driver's stop command. A loop operation parked on a need is woken
// so its driver settles it now rather than when the need expires. The cancel
// cascades to any child operations the operation placed mid-flight, so hanging up
// a call stops the work it spawned.
func (s *Service) Cancel(ctx context.Context, id string) (storage.Operation, error) {
	op, err := s.store.RequestOperationCancel(ctx, id)
	if err != nil {
		return storage.Operation{}, err
	}
	s.pushCancel(ctx, op, "canceled")
	if _, event := s.eventDrivers[op.Kind]; !event {
		if err := s.store.WithdrawOperationNeeds(ctx, op.ID, s.clock.Now().UTC()); err != nil {
			s.logger.Error("operation: wake canceled operation", "operation", op.ID, "error", err)
		}
	}
	s.cascadeCancelChildren(ctx, id)
	return op, nil
}

// cascadeCancelChildren stamps a cancel on every open child an operation placed and
// pushes each event-mode child's stop command. A loop-driven child (a browser run)
// observes the cancel stamp before its next step; an event-mode child gets its stop
// command enqueued. Best-effort: the parent cancel already stands, so a failure to
// reach a child is logged and left to the child's own lifecycle.
func (s *Service) cascadeCancelChildren(ctx context.Context, parentID string) {
	children, err := s.store.CancelChildOperations(ctx, parentID)
	if err != nil {
		s.logger.Error("operation: cascade cancel children", "operation", parentID, "error", err)
		return
	}
	for _, childID := range children {
		child, err := s.store.GetOperation(ctx, childID)
		if err != nil {
			s.logger.Error("operation: load canceled child", "operation", childID, "error", err)
			continue
		}
		s.pushCancel(ctx, child, "parent_canceled")
	}
}

// Pause stamps a pause request on a live operation, leaving it resumable.
func (s *Service) Pause(ctx context.Context, id string) (storage.Operation, error) {
	return s.store.RequestOperationPause(ctx, id)
}

// NeedAnswer is a decision on an operation need from the parent or a human via the
// parent. Approve authorizes the gated effect; a false Approve denies it.
// ActionDigest must match the need's stored digest, or the answer is treated as a
// denial so a stale or redirected decision cannot authorize a different effect.
// InputCiphertext is the sealed one-shot the resuming driver reads once (an OTP, an
// account number); Decision carries only non-secret verdict metadata.
type NeedAnswer struct {
	Approve         bool
	ActionDigest    string
	Decision        []byte
	InputCiphertext []byte
}

// AnswerNeed applies a decision to a pending operation need and resumes its
// operation. An answer whose action digest does not match the pending need is
// downgraded to a denial rather than authorizing the wrong effect. An already
// resolved need (a redelivered answer, or an answer racing the expiry sweep) is an
// idempotent no-op, not an error.
func (s *Service) AnswerNeed(ctx context.Context, needID string, ans NeedAnswer) error {
	need, err := s.store.GetOperationNeed(ctx, needID)
	if err != nil {
		return err
	}
	approve := ans.Approve
	if need.ActionDigest != "" && ans.ActionDigest != need.ActionDigest {
		approve = false
	}
	event := storage.OpEventWrite{Kind: "operation.need_answered", Data: needAnsweredData(needID, approve)}
	// The decision names who answered, for the record of the rule that asked.
	var meta struct {
		DecidedBy string `json:"decided_by"`
	}
	_ = json.Unmarshal(ans.Decision, &meta)
	err = s.mutate(ctx, need.OperationID, func(m *Mutation) error {
		if err := m.AnswerNeed(ctx, storage.AnswerNeed{
			NeedID: needID, Approve: approve, Decision: ans.Decision,
			InputCiphertext: ans.InputCiphertext, Event: event, At: s.clock.Now().UTC(),
			DecidedBy: meta.DecidedBy,
		}); err != nil {
			return err
		}
		// An event driver may push the decision onto a live interaction (a phone
		// call hears the verdict). The push is enqueued as a command, so it runs
		// outside the transaction and a retry never repeats it.
		if d, ok := s.eventDrivers[m.Op().Kind]; ok {
			if hook, ok := d.(NeedAnsweredHook); ok {
				return hook.OnNeedAnswered(ctx, m, need, approve)
			}
		}
		return nil
	})
	if errors.Is(err, storage.ErrNeedNotPending) {
		return nil
	}
	if err != nil {
		return err
	}
	// Fold the resolved need into any live invocation parked on it. An approval
	// resumes the invocation to re-authorize and dispatch; a denial settles it and
	// speaks the refusal into the call. A need with no parked invocation (an ordinary
	// loop need, or a commitment) folds to nothing.
	if approve {
		return resumeInvocationOnNeed(ctx, s.store, s.invocationKick, needID)
	}
	return settleInvocationDeniedOnNeed(ctx, s.store, s.commandKick, needID, invErrApprovalDenied, s.clock.Now().UTC(), s.logger)
}

// Resume moves a paused or waiting operation back to running so the runner
// re-leases it. A terminal or already-running operation is left untouched.
func (s *Service) Resume(ctx context.Context, id string) error {
	return s.mutate(ctx, id, func(m *Mutation) error {
		if m.Op().Status == storage.OpRunning || storage.OperationTerminal(m.Op().Status) {
			return nil
		}
		return m.Transition(ctx, storage.OpRunning, "")
	})
}

// RouteChildSettled folds a settled child operation's outcome back into the live
// operation that placed it. The runner's wake delivery calls it for a terminal wake
// whose operation has a parent, instead of routing that wake to a task. It completes
// the invocation that placed the child and enqueues its delivery into the parent's
// live session, then runs the parent driver's child-settled hook so a parent kept
// open past the end of its session settles once its last child resolves. A child the
// store no longer knows, or one not yet terminal, folds to nothing.
//
// It satisfies the runner's ChildWakeRouter.
func (s *Service) RouteChildSettled(ctx context.Context, childOperationID string) error {
	child, err := s.store.GetOperation(ctx, childOperationID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !storage.OperationTerminal(child.Status) {
		// A mid-run wake (a need the child raised); the fold acts only on the terminal
		// outcome, so there is nothing to do until the child settles.
		return nil
	}
	if err := s.completeInvocationForChild(ctx, child); err != nil {
		return err
	}
	if child.ParentOperationID == "" {
		return nil
	}
	// A loop parent parked on this child (Handle.ParkForChild) is leasable from
	// now, and the row's trigger kicks the runners to re-drive it.
	if _, err := s.store.WakeParkedOperation(ctx, child.ParentOperationID); err != nil {
		return err
	}
	return s.mutate(ctx, child.ParentOperationID, func(m *Mutation) error {
		if storage.OperationTerminal(m.Op().Status) {
			return nil
		}
		driver, ok := s.eventDrivers[m.Op().Kind]
		if !ok {
			return nil
		}
		hook, ok := driver.(ChildSettledHook)
		if !ok {
			return nil
		}
		return hook.OnChildSettled(ctx, m, child)
	})
}

// completeInvocationForChild settles the invocation that placed a child from the
// child's terminal outcome and enqueues its delivery into the live session. It is a
// no-op when no invocation placed the child or the invocation already folded, so a
// redelivered child wake settles it once.
func (s *Service) completeInvocationForChild(ctx context.Context, child storage.Operation) error {
	inv, err := s.store.GetOperationInvocationByChild(ctx, child.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if storage.InvocationTerminal(inv.Status) {
		return nil
	}
	status, code := invocationOutcomeForChild(child)
	result, labels := childInvocationResult(child)
	settled, err := s.store.SettleInvocationFromChild(ctx, inv.ID, status, code, result, labels, s.clock.Now().UTC())
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	enqueueInvocationDelivery(ctx, s.store, s.commandKick, settled, s.logger)
	return nil
}

// invocationOutcomeForChild maps a child operation's terminal status onto the
// invocation status and error code the fold records.
func invocationOutcomeForChild(child storage.Operation) (status, code string) {
	switch child.Status {
	case storage.OpCompleted:
		return storage.InvocationCompleted, ""
	case storage.OpCanceled:
		return storage.InvocationCanceled, childErrorCode(child, "child_canceled")
	case storage.OpIndeterminate:
		return storage.InvocationIndeterminate, childErrorCode(child, "child_indeterminate")
	default:
		return storage.InvocationFailed, childErrorCode(child, "child_failed")
	}
}

// childErrorCode prefers the child's own error code, falling back to a stable code
// when the child settled without one.
func childErrorCode(child storage.Operation, fallback string) string {
	if child.ErrorCode != "" {
		return child.ErrorCode
	}
	return fallback
}

// childInvocationResult renders a completed child's outcome as the invocation result
// the release gate declassifies for the live call: the child's own progress summary,
// labeled untrusted and public because it is the product of the child's (web) work.
// A child that did not complete carries no result; its status alone drives what the
// agent is told to say.
func childInvocationResult(child storage.Operation) (result, labels []byte) {
	if child.Status != storage.OpCompleted {
		return nil, nil
	}
	summary := child.ProgressSummary
	if summary == "" {
		summary = "completed"
	}
	result, _ = json.Marshal(map[string]any{"summary": summary})
	labels, _ = json.Marshal(map[string]shadway.SecurityLabel{
		"summary": shadway.SecurityLabel{
			Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic,
		}.Normalized(),
	})
	return result, labels
}

// pushCancel enqueues an event driver's stop command for a canceled operation. It
// is best-effort: the cancel request is already stamped durably, so a failed push
// is retried by the poll path rather than propagated.
func (s *Service) pushCancel(ctx context.Context, op storage.Operation, reason string) {
	driver, ok := s.eventDrivers[op.Kind]
	if !ok || storage.OperationTerminal(op.Status) {
		return
	}
	if err := s.mutate(ctx, op.ID, func(m *Mutation) error {
		return driver.OnCancel(ctx, m, reason)
	}); err != nil {
		s.logger.Error("operation: enqueue cancel command", "operation", op.ID, "error", err)
	}
}

// mutate runs fn against a CAS-fenced Mutation, reloading and retrying on a
// version conflict so a concurrent writer that moved the row first does not lose
// the caller's change. Every off-loop driver call (Ingest, OnCancel,
// OnAuthorityChanged) and the service's own transitions run through here.
func (s *Service) mutate(ctx context.Context, id string, fn func(*Mutation) error) error {
	for attempt := 0; ; attempt++ {
		op, err := s.store.GetOperation(ctx, id)
		if err != nil {
			return err
		}
		m := &Mutation{store: s.store, guard: s.guard, effectGuard: s.effectGuard, clock: s.clock, op: op}
		err = fn(m)
		if errors.Is(err, storage.ErrVersionConflict) && attempt < s.maxRetries {
			continue
		}
		return err
	}
}

// snapshotOf maps a stored operation to the bounded snapshot the parent plans
// against. It carries no event stream and no secret: only status, phase,
// progress, extracted facts, and evidence pointers. Needs are attached in a later
// phase when the needs table has queries.
func snapshotOf(op storage.Operation) agent.OperationSnapshot {
	snap := agent.OperationSnapshot{
		ID: op.ID, Kind: op.Kind, Status: op.Status, Phase: op.Phase,
		Progress: op.ProgressSummary, Facts: op.Facts, EvidenceRefs: op.EvidenceRefs,
		UpdatedAt: op.UpdatedAt,
	}
	if storage.OperationTerminal(op.Status) {
		snap.Outcome = op.ProgressSummary
		snap.Observed = op.Status == storage.OpCompleted && outcomeObserved(op.Outcome)
	}
	return snap
}

// OutcomeObserved is the outcome key a driver sets when the operation changed
// nothing outside and its evidence records what it saw: a browser run that
// only read pages. The parent then counts it as a read.
const OutcomeObserved = "observed"

func outcomeObserved(outcome []byte) bool {
	var o map[string]any
	if json.Unmarshal(outcome, &o) != nil {
		return false
	}
	v, _ := o[OutcomeObserved].(bool)
	return v
}

// needsSnapshot maps an operation's pending needs onto the bounded need summaries
// the parent plans against. It carries the need kind, id, and question, never the
// answer fields or any secret.
func needsSnapshot(needs []storage.OperationNeed) []agent.OperationNeed {
	if len(needs) == 0 {
		return nil
	}
	out := make([]agent.OperationNeed, 0, len(needs))
	for _, n := range needs {
		out = append(out, agent.OperationNeed{
			Kind: agent.OperationNeedKind(n.Kind), NeedID: n.ID, Summary: n.Question,
		})
	}
	return out
}

// needAnsweredData is the secret-free event payload recorded when a need is
// resolved: the need id and whether it was approved.
func needAnsweredData(needID string, approved bool) []byte {
	b, _ := json.Marshal(map[string]any{"need": needID, "approved": approved})
	return b
}

// systemClock is the default wall clock the service stamps mutations with when the
// app does not inject one.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }
