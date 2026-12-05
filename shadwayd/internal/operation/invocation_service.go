package operation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Error codes an invocation settles with when the pipeline refuses or cannot run
// a live in-call action. They are stable categories, not vendor strings: the phone
// ingress turns each into a line the agent can speak, and the audit trail keeps
// the exact reason.
const (
	invErrOperationNotLive = "operation_not_live"
	invErrOutOfBounds      = "out_of_bounds"
	invErrInvalidParams    = "invalid_params"
	invErrExecuteFailed    = "execute_error"
	invErrAdmissionDefer   = "admission_deferred"
	// invErrChildDepthExceeded refuses a child placement that would nest operations
	// deeper than the runtime allows; invErrChildRecursion refuses one whose kind
	// matches the operation placing it (a call spawning a call); invErrChildLimit
	// refuses one that would exceed the per-operation open-child cap.
	invErrChildDepthExceeded = "child_depth_exceeded"
	invErrChildRecursion     = "child_recursion_blocked"
	invErrChildLimit         = "child_limit_reached"
	// invErrApprovalDenied settles an action a person declined; invErrApprovalStale an
	// action whose shape drifted since it was approved (the approval no longer binds);
	// invErrApprovalTimedOut an approval hold that lapsed with no answer;
	// invErrApprovalUnavailable a pause that no approval can clear (an unsupported
	// protected sink); invErrNeedPending an action that could not open its approval
	// need because the call already has one open.
	invErrApprovalDenied      = "approval_denied"
	invErrApprovalStale       = "approval_stale"
	invErrApprovalTimedOut    = "approval_timed_out"
	invErrApprovalUnavailable = "approval_unavailable"
	invErrNeedPending         = "need_pending"
)

// CmdDeliverInvocationResult is the operation command that pushes a terminal
// invocation's outcome into the live session that hosts it. The InvocationService
// enqueues it after settling; the owning operation's event driver executes it,
// projecting the result against the counterparty before it reaches the call. The
// command kind is defined here, beside its producer, and consumed by the driver.
const CmdDeliverInvocationResult = "deliver_invocation_result"

// DeliverInvocationPayload names the invocation whose outcome a delivery command
// carries. The command reads the authoritative row; the payload is only the pointer.
type DeliverInvocationPayload struct {
	InvocationID string `json:"invocation_id"`
}

// deliveryCommandID is the deterministic id a delivery command is enqueued under, so
// enqueuing it twice (the settle path and the recovery scan) inserts one command.
func deliveryCommandID(invocationID string) string {
	return "deliver:" + invocationID
}

// LiveCompiler compiles a proposal a live counterparty's dialogue produced into an
// authorized-shape action, seeding an untrusted baseline so a value the caller
// merely spoke can never claim the trust the loop's own planner has.
// *runtimeadapt.ActionResolver satisfies it through CompileLive.
type LiveCompiler interface {
	CompileLive(ctx context.Context, task agent.Task, state agent.State, proposal shadway.ProposedAction) (shadway.Action, error)
}

// ActionExecutor runs one authorized action through the effect-intent machine, the
// same boundary the agent loop reaches. *execution.Executor satisfies it.
type ActionExecutor interface {
	Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error)
}

// TaskStateLoader loads the owning task's verified task and state, the view the
// compiler and gateway judge a live action against. *runtimeadapt.Store satisfies
// it.
type TaskStateLoader interface {
	LoadTask(ctx context.Context, taskID string) (agent.Task, error)
	LoadState(ctx context.Context, taskID string) (agent.State, error)
}

// InvocationConfig paces the retry of a transiently failing invocation.
type InvocationConfig struct {
	// MaxAttempts caps transient retries before an invocation is failed for good, so
	// a permanently broken effect cannot spin forever. Attempts are counted by the
	// lease, so this bounds real dispatch attempts.
	MaxAttempts int
	// RetryBackoff delays a rescheduled invocation before it is re-leased.
	RetryBackoff time.Duration
	// ApprovalHold bounds how long a live action's approval need waits before the
	// hold lapses. It is the invocation's own deadline, shorter than the call, so an
	// approval a person never gives times out and the agent moves on rather than
	// leaving the invocation parked for the life of the call.
	ApprovalHold time.Duration
}

const (
	defaultInvocationMaxAttempts  = 5
	defaultInvocationRetryBackoff = 2 * time.Second
	defaultInvocationApprovalHold = 3 * time.Minute
)

// InvocationService authorizes and runs one live in-call action through the exact
// ordinary pipeline: compile (with an untrusted live-dialogue baseline), gateway
// evaluate, requirements narrowing, then the effect-intent executor. It never
// parks or drives the owning operation and holds no runner state; the
// InvocationRunner leases work and calls Settle under the lease.
//
// The whole point is that a phone call and the agent loop authorize by one
// definition. Compile, gateway, and requirements are the same code the loop runs;
// only the trust baseline of the params differs, and that is runtime-supplied, not
// model-authored.
type InvocationService struct {
	store    *storage.Store
	loader   TaskStateLoader
	compiler LiveCompiler
	executor ActionExecutor
	// verifier runs the adversarial check when an action's consequence requires one.
	// Nil fails a required check closed, matching the loop with no verifier wired.
	verifier agent.Verifier
	// issuer mints delegated authority for a channel that drives an autonomous
	// sub-agent. Nil forwards the mandate's own prohibitions and spend ceiling.
	issuer agent.AuthorityIssuer
	clock  shadway.Clock
	cfg    InvocationConfig
	logger *slog.Logger
	// commandKick wakes the operation command dispatcher the instant a delivery is
	// enqueued, so a settled result reaches the live call without waiting for the
	// recovery sweep. Nil falls back to the sweep, which still delivers, just later.
	commandKick func()
}

// InvocationDeps are the service's collaborators. Store, Loader, Compiler,
// Executor, and Clock are required; Verifier, Issuer, and Logger are optional.
type InvocationDeps struct {
	Store    *storage.Store
	Loader   TaskStateLoader
	Compiler LiveCompiler
	Executor ActionExecutor
	Verifier agent.Verifier
	Issuer   agent.AuthorityIssuer
	Clock    shadway.Clock
	Logger   *slog.Logger
	// CommandKick wakes the operation command dispatcher after a delivery is enqueued.
	// Optional; nil leaves delivery to the recovery sweep.
	CommandKick func()
}

// NewInvocationService builds the service and validates its required collaborators.
func NewInvocationService(d InvocationDeps, cfg InvocationConfig) (*InvocationService, error) {
	if d.Store == nil || d.Loader == nil || d.Compiler == nil || d.Executor == nil || d.Clock == nil {
		return nil, fmt.Errorf("operation: Store, Loader, Compiler, Executor, and Clock are required")
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultInvocationMaxAttempts
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = defaultInvocationRetryBackoff
	}
	if cfg.ApprovalHold <= 0 {
		cfg.ApprovalHold = defaultInvocationApprovalHold
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &InvocationService{
		store: d.Store, loader: d.Loader, compiler: d.Compiler, executor: d.Executor,
		verifier: d.Verifier, issuer: d.Issuer, clock: d.Clock, cfg: cfg, logger: logger,
		commandKick: d.CommandKick,
	}, nil
}

// enqueueDelivery records the durable command that pushes a settled invocation's
// outcome into its live session, then kicks the dispatcher so it sends promptly.
func (s *InvocationService) enqueueDelivery(ctx context.Context, inv storage.OperationInvocation) {
	enqueueInvocationDelivery(ctx, s.store, s.commandKick, inv, s.logger)
}

// enqueueInvocationDelivery records the durable command that pushes a settled
// invocation's outcome into its live session, then kicks the dispatcher so it sends
// promptly. The command is idempotent on its deterministic id, so the settle path,
// the answer fold, and the recovery sweep enqueuing the same delivery all collapse to
// one command. A failed enqueue is logged, not fatal: the invocation is already
// settled, and the recovery sweep re-enqueues it. Only event-mode operations host
// invocations that deliver to a live session, so this is only reached for them.
func enqueueInvocationDelivery(ctx context.Context, store *storage.Store, commandKick func(), inv storage.OperationInvocation, logger *slog.Logger) {
	payload, err := json.Marshal(DeliverInvocationPayload{InvocationID: inv.ID})
	if err != nil {
		logger.Error("operation: marshal delivery payload", "invocation", inv.ID, "error", err)
		return
	}
	if _, _, err := store.EnqueueOperationCommand(ctx, deliveryCommandID(inv.ID), inv.OperationID, CmdDeliverInvocationResult, payload); err != nil {
		logger.Error("operation: enqueue invocation delivery", "invocation", inv.ID, "error", err)
		return
	}
	if commandKick != nil {
		commandKick()
	}
}

// resumeInvocationOnNeed returns the invocation parked on a resolved need to the
// queue and wakes the invocation runner to re-lease it. On the resume pass the action
// re-authorizes fresh; the answered approval clears the pause and it dispatches. It is
// a no-op when no invocation is parked on the need (an ordinary loop need, or a
// commitment need) or when the invocation already left the waiting state.
func resumeInvocationOnNeed(ctx context.Context, store *storage.Store, invocationKick func(), needID string) error {
	inv, err := store.GetOperationInvocationByNeed(ctx, needID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if inv.Status != storage.InvocationWaiting {
		return nil
	}
	if _, err := store.ResumeOperationInvocation(ctx, inv.ID); err != nil {
		return err
	}
	if invocationKick != nil {
		invocationKick()
	}
	return nil
}

// settleInvocationDeniedOnNeed settles the invocation parked on a need terminally
// when the need resolved against it (a denial, or a lapsed approval hold) and
// enqueues its delivery so the live call hears the outcome. It is a no-op when no
// invocation is parked on the need or it already settled.
func settleInvocationDeniedOnNeed(ctx context.Context, store *storage.Store, commandKick func(), needID, code string, now time.Time, logger *slog.Logger) error {
	inv, err := store.GetOperationInvocationByNeed(ctx, needID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if storage.InvocationTerminal(inv.Status) {
		return nil
	}
	settled, err := store.FailOperationInvocation(ctx, inv.ID, storage.InvocationDenied, code, now)
	if err != nil {
		return err
	}
	enqueueInvocationDelivery(ctx, store, commandKick, settled, logger)
	return nil
}

// Settle runs one leased invocation through the full action pipeline and records
// its outcome, every write fenced on the lease the runner holds. A guard denial,
// an integrity failure, or a spent retry budget settles the invocation terminally;
// a platform admission deferral or a transient transport error reschedules it for
// a later attempt so the runner re-leases it. It returns the settled row for the
// runner's completion broadcast, or ErrLeaseLost when the lease was taken over
// mid-flight, which the runner drops silently.
//
// It fails closed at every gate: an operation that is gone or no longer running, a
// tool outside the operation's manifest, a params payload that will not decode, or
// a compile rejection all deny the action rather than guess.
func (s *InvocationService) Settle(ctx context.Context, inv storage.OperationInvocation) (settled storage.OperationInvocation, err error) {
	now := s.clock.Now().UTC()

	// A terminal invocation on an event-mode operation has a live session waiting for
	// its outcome. Enqueue its delivery once, after the settle, from a defer so every
	// terminal branch is covered without threading the enqueue through each. The
	// enqueue is idempotent and the ingress path arbitrates against it, so a fast
	// action delivered synchronously is not delivered twice.
	var op storage.Operation
	defer func() {
		if err == nil && op.RunMode == storage.RunModeEvent && storage.InvocationTerminal(settled.Status) {
			s.enqueueDelivery(ctx, settled)
		}
	}()

	op, err = s.store.GetOperation(ctx, inv.OperationID)
	if errors.Is(err, storage.ErrNotFound) {
		return s.deny(ctx, inv, invErrOperationNotLive, now)
	}
	if err != nil {
		return inv, err
	}
	// The owning operation must still be live. A call that ended, paused, or was
	// canceled cannot host a new action: decline rather than act into a dead session.
	if op.Status != storage.OpRunning {
		return s.deny(ctx, inv, invErrOperationNotLive, now)
	}

	// Load the owning task's verified task and state. This is the same view the loop
	// authorizes against: the mandate, the task's grants, its counterparties, and the
	// history the provenance pass reads.
	task, err := s.loader.LoadTask(ctx, op.TaskID)
	if err != nil {
		return inv, err
	}
	state, err := s.loader.LoadState(ctx, op.TaskID)
	if err != nil {
		return inv, err
	}

	// The manifest bounds are a pre-authorization ceiling: the tools the operation
	// was even offered. It is defense in depth, not the primary gate, so an operation
	// that declares no manifest yet falls through to the full pipeline, which is
	// itself fail-closed on grant and gateway.
	if !toolWithinBounds(op.Bounds, inv.ActionName) {
		return s.deny(ctx, inv, invErrOutOfBounds, now)
	}

	var params map[string]any
	if len(inv.Params) > 0 {
		if err := json.Unmarshal(inv.Params, &params); err != nil {
			return s.deny(ctx, inv, invErrInvalidParams, now)
		}
	}
	proposal := shadway.ProposedAction{Name: inv.ActionName, Params: params}
	action, err := s.compiler.CompileLive(ctx, task, state, proposal)
	if err != nil {
		var pe *agent.ProposalError
		if errors.As(err, &pe) {
			// A rejection the voice agent can act on (unknown tool, schema mismatch,
			// unauthorized disclosure), not an infrastructure failure. Record the reason;
			// the phone ingress turns it into a repair the agent retries against.
			return s.deny(ctx, inv, string(pe.Reason), now)
		}
		return inv, err
	}

	decision := gateway.Evaluate(task.Mandate, action, state.GatewayState(), now)
	decision, _, err = agent.ApplyRequirements(task, &state, action, decision, s.verifyFunc(ctx, inv.ID))
	if err != nil {
		return inv, err
	}

	// A pause means a person must decide. On the first pass this opens an approval
	// need and parks the invocation while the call stays live; on the resume pass,
	// once the need is answered, the pause is cleared to an allow and the action
	// dispatches. Only an approval a person actually gave, bound to this exact action
	// shape, clears the pause. A paused child placement is held the same way — the
	// child is not placed until the approval clears.
	if decision.Verdict == shadway.Pause {
		return s.handlePause(ctx, inv, task, action, decision, now)
	}

	switch decision.Verdict {
	case shadway.Allow:
		// A child operation traverses the same executor placement the loop uses; the
		// runtime threads backend-owned parent/origin context so the child's terminal
		// wake folds back into this invocation. An inline action settles here directly.
		if action.Execution == shadway.ExecutionOperation {
			return s.dispatchChild(ctx, inv, op, task, action, decision, now)
		}
		return s.dispatch(ctx, inv, task, action, decision, now)
	default:
		return s.deny(ctx, inv, decision.Reason, now)
	}
}

// handlePause turns a paused live action into an approval need on the first pass and
// resolves it on the resume pass. The phone operation stays running throughout: only
// the invocation waits, so the call keeps talking while a person decides. The
// approval is bound to the action's digest, so an action whose shape drifted since it
// was approved is refused rather than run under a stale decision.
func (s *InvocationService) handlePause(ctx context.Context, inv storage.OperationInvocation, task agent.Task, action shadway.Action, decision shadway.Decision, now time.Time) (storage.OperationInvocation, error) {
	// A pause no approval can clear (a protected sink that cannot hold the value) is a
	// hard refusal: an approve prompt would not help, so deny and let the person see
	// the limit rather than park on an unanswerable need.
	if decision.Reason == "requirements:protected_sink_unsupported" {
		return s.deny(ctx, inv, invErrApprovalUnavailable, now)
	}

	if inv.NeedID == "" {
		return s.parkForApproval(ctx, inv, action, decision, now)
	}

	need, err := s.store.GetOperationNeed(ctx, inv.NeedID)
	if errors.Is(err, storage.ErrNotFound) {
		// The need vanished (an admin purge); re-raise rather than strand the action.
		return s.parkForApproval(ctx, inv, action, decision, now)
	}
	if err != nil {
		return inv, err
	}
	switch need.Status {
	case storage.NeedPending:
		// A redrive re-leased the invocation while its approval is still open. Re-park
		// on the same need rather than opening a second one against the one-pending
		// index; the answer path resumes it.
		return s.park(ctx, inv, inv.NeedID, now)
	case storage.NeedAnswered:
		// A denial never resumes an invocation, so an answered approval need reached
		// here is a grant. It still must bind to this exact action: a drifted shape is
		// refused. Re-authorization already ran fresh above (compile, gateway,
		// requirements against the current task and mandate), so dispatch runs from a
		// current decision, never a stale pre-approval one.
		if agent.ActionDigest(action) != need.ActionDigest {
			return s.deny(ctx, inv, invErrApprovalStale, now)
		}
		return s.dispatch(ctx, inv, task, action, decision, now)
	default:
		// Expired or canceled: the hold lapsed or was withdrawn before an answer.
		return s.deny(ctx, inv, invErrApprovalTimedOut, now)
	}
}

// parkForApproval opens a non-parking approval need for a paused action and parks
// the invocation on it. ErrNeedPending means the call already has an open need, so
// the action waits its turn: deny it for now rather than race two asks, and the
// agent can retry.
func (s *InvocationService) parkForApproval(ctx context.Context, inv storage.OperationInvocation, action shadway.Action, decision shadway.Decision, now time.Time) (storage.OperationInvocation, error) {
	expires := now.Add(s.cfg.ApprovalHold)
	need, err := s.store.RaiseInvocationNeed(ctx, storage.InvocationNeed{
		OperationID:  inv.OperationID,
		Kind:         storage.NeedApproval,
		Question:     approvalQuestion(action, decision),
		ActionDigest: agent.ActionDigest(action),
		ExpiresAt:    &expires,
	})
	if errors.Is(err, storage.ErrNeedPending) {
		// A need is already open on this call. If it is this exact action's approval — a
		// redrive after a lease takeover lost the park between raising the need and
		// parking on it — adopt it rather than strand the action behind an orphan need.
		// Otherwise the call is busy with another ask, so the action waits its turn.
		if existing, ok := s.pendingApprovalFor(ctx, inv.OperationID, agent.ActionDigest(action)); ok {
			return s.park(ctx, inv, existing.ID, now)
		}
		return s.deny(ctx, inv, invErrNeedPending, now)
	}
	if err != nil {
		return inv, err
	}
	return s.park(ctx, inv, need.ID, now)
}

// pendingApprovalFor returns the operation's open approval need when it binds to the
// given action digest, so a redrive can adopt a need a lost park left behind. Only
// one need is ever pending per operation, so this is the sole open ask.
func (s *InvocationService) pendingApprovalFor(ctx context.Context, operationID, digest string) (storage.OperationNeed, bool) {
	needs, err := s.store.ListPendingOperationNeeds(ctx, operationID)
	if err != nil {
		return storage.OperationNeed{}, false
	}
	for _, n := range needs {
		if n.Kind == storage.NeedApproval && n.ActionDigest == digest {
			return n, true
		}
	}
	return storage.OperationNeed{}, false
}

// park moves the leased invocation to waiting on an approval need. A lost lease is
// returned as-is: a takeover owns the invocation now, and the runner drops it.
func (s *InvocationService) park(ctx context.Context, inv storage.OperationInvocation, needID string, now time.Time) (storage.OperationInvocation, error) {
	return s.store.WaitOperationInvocation(ctx, storage.InvocationWait{
		ID: inv.ID, LeaseToken: inv.LeaseToken, Phase: storage.InvocationWaitApproval, NeedID: needID,
	})
}

// approvalQuestion is the human-readable ask an approval need carries: the action
// awaiting a decision and the requirement that raised it. It states what will run,
// not a secret, so it is safe to surface to the approver.
func approvalQuestion(action shadway.Action, decision shadway.Decision) string {
	return fmt.Sprintf("approve %s (%s)", action.Name, decision.Reason)
}

// dispatch executes an allowed action through the effect-intent machine under a
// deterministic per-invocation idempotency key, so a redrive resumes the same
// effect rather than authorizing a new one. It settles the invocation from the
// executor's outcome: a placed effect completes with its projected result, a
// platform deferral reschedules, an indeterminate outcome settles indeterminate,
// and a transport error retries within the attempt budget.
func (s *InvocationService) dispatch(ctx context.Context, inv storage.OperationInvocation, task agent.Task, action shadway.Action, decision shadway.Decision, now time.Time) (storage.OperationInvocation, error) {
	grant, ok := task.Grant(action.Capability())
	if !ok {
		// The mandate authorizes the action but the task holds no grant for its
		// capability: an issuance drift, surfaced as a denial the audit records.
		return s.deny(ctx, inv, agent.ErrCodeNoGrant, now)
	}

	authority := shadway.Authority{
		Prohibitions:  task.Mandate.Prohibitions,
		MaxSpendMinor: task.Mandate.Limits.MaxSpendMinor,
	}
	if s.issuer != nil {
		issued, err := s.issuer.Issue(ctx, task, action)
		if err != nil {
			return inv, fmt.Errorf("operation: issue authority for invocation %s: %w", inv.ID, err)
		}
		authority = issued
	}

	outcome, err := s.executor.Execute(ctx, channel.ExecuteRequest{
		Capability:     grant.Capability,
		Action:         action,
		Decision:       decision,
		CredentialRef:  grant.CredentialRef,
		IdempotencyKey: invocationExecutionKey(task.ID, inv.ID),
		Authority:      authority,
	})
	if err != nil {
		return s.retryOrFail(ctx, inv, invErrExecuteFailed, now)
	}
	if !outcome.DeferUntil.IsZero() {
		// Platform admission deferred the effect: nothing ran, nothing was charged.
		// Reschedule the same key so a later attempt re-admits, not a retry of a
		// failure.
		return s.reschedule(ctx, inv, invErrAdmissionDefer, outcome.DeferUntil)
	}

	res := outcome.Result
	switch {
	case res.Indeterminate:
		// The effect may or may not have landed. The executor's intent stays
		// resumable, but the live turn must not claim success, so settle indeterminate.
		return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationIndeterminate, res.Err, now)
	case res.OK:
		result, labels := marshalResult(res)
		return s.store.CompleteOperationInvocation(ctx, storage.InvocationResult{
			ID: inv.ID, LeaseToken: inv.LeaseToken, Result: result, ResultLabels: labels, At: now,
		})
	default:
		// A definite provider failure is terminal with its stable code.
		return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationFailed, res.Err, now)
	}
}

// maxChildDepth bounds how deep durable operations may nest through live
// invocations: the root call is depth 0, the run it places depth 1, and nothing may
// place a child at depth 3. It stops an unbounded chain of operations spawning
// operations. maxOpenChildInvocations bounds how many children one operation may have
// in flight at once, a per-operation fan-out cap on top of the mandate-scope one.
const (
	maxChildDepth           = 2
	maxOpenChildInvocations = 4
)

// dispatchChild places a durable child operation for an allowed operation-mode
// action and parks the invocation on it. It first refuses a placement that would
// recurse into the same kind, nest too deep, or exceed the per-operation child cap —
// each a stable denial the agent hears rather than an unbounded fan-out. The child is
// placed through the same executor the loop uses, with backend-owned parent/origin
// context threaded on the request so the provider writes the linkage at claim; the
// child's terminal wake later folds back into this invocation. The invocation itself
// does not settle here: it waits on the child, so the ingress tells the agent the
// work started rather than finished.
func (s *InvocationService) dispatchChild(ctx context.Context, inv storage.OperationInvocation, op storage.Operation, task agent.Task, action shadway.Action, decision shadway.Decision, now time.Time) (storage.OperationInvocation, error) {
	if code, refuse, err := s.childPlacementRefusal(ctx, op, action); err != nil {
		return inv, err
	} else if refuse {
		return s.deny(ctx, inv, code, now)
	}

	grant, ok := task.Grant(action.Capability())
	if !ok {
		return s.deny(ctx, inv, agent.ErrCodeNoGrant, now)
	}

	authority := shadway.Authority{
		Prohibitions:  task.Mandate.Prohibitions,
		MaxSpendMinor: task.Mandate.Limits.MaxSpendMinor,
	}
	if s.issuer != nil {
		issued, err := s.issuer.Issue(ctx, task, action)
		if err != nil {
			return inv, fmt.Errorf("operation: issue authority for invocation %s: %w", inv.ID, err)
		}
		authority = issued
	}

	outcome, err := s.executor.Execute(ctx, channel.ExecuteRequest{
		Capability:         grant.Capability,
		Action:             action,
		Decision:           decision,
		CredentialRef:      grant.CredentialRef,
		IdempotencyKey:     invocationExecutionKey(task.ID, inv.ID),
		Authority:          authority,
		ParentOperationID:  inv.OperationID,
		OriginInvocationID: inv.ID,
	})
	if err != nil {
		return s.retryOrFail(ctx, inv, invErrExecuteFailed, now)
	}
	if !outcome.DeferUntil.IsZero() {
		return s.reschedule(ctx, inv, invErrAdmissionDefer, outcome.DeferUntil)
	}

	res := outcome.Result
	switch {
	case res.Indeterminate:
		return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationIndeterminate, res.Err, now)
	case res.OK && res.Operation != nil:
		// The child was placed. Park the invocation on it, which records the child link
		// and reclassifies the invocation post-call-ok in one fenced write: the child's
		// terminal wake resumes and settles this invocation later, and the placement
		// outlives the call that spawned it.
		return s.store.WaitInvocationOnChild(ctx, inv.ID, inv.LeaseToken, res.Operation.ID)
	case res.OK:
		// An operation-mode action returned no placement receipt. A well-behaved
		// operation channel always returns one; treat the missing placement as a
		// completed inline result rather than parking on a child that was never placed.
		result, labels := marshalResult(res)
		return s.store.CompleteOperationInvocation(ctx, storage.InvocationResult{
			ID: inv.ID, LeaseToken: inv.LeaseToken, Result: result, ResultLabels: labels, At: now,
		})
	default:
		return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationFailed, res.Err, now)
	}
}

// childPlacementRefusal reports the stable denial code, if any, for placing a child
// operation of the given action under op. It refuses same-kind recursion (a call
// spawning a call), nesting past maxChildDepth, and a placement that would exceed the
// per-operation open-child cap.
func (s *InvocationService) childPlacementRefusal(ctx context.Context, op storage.Operation, action shadway.Action) (code string, refuse bool, err error) {
	// The placed operation's kind is the action name (browser.run places "browser.run").
	// Refusing a child of the placing operation's own kind blocks the recursion that
	// matters most — a live call placing another call — without a provider-specific list.
	if action.Name == op.Kind {
		return invErrChildRecursion, true, nil
	}
	depth, err := s.operationDepth(ctx, op)
	if err != nil {
		return "", false, err
	}
	if depth >= maxChildDepth {
		return invErrChildDepthExceeded, true, nil
	}
	open, err := s.store.CountOpenChildInvocations(ctx, op.ID)
	if err != nil {
		return "", false, err
	}
	if open >= maxOpenChildInvocations {
		return invErrChildLimit, true, nil
	}
	return "", false, nil
}

// operationDepth counts how many parent operations an operation nests under, walking
// the parent chain. The root of a chain is depth 0. The walk is bounded a couple of
// hops past the limit so a cycle (which the schema's foreign key should preclude)
// cannot spin.
func (s *InvocationService) operationDepth(ctx context.Context, op storage.Operation) (int, error) {
	depth := 0
	parentID := op.ParentOperationID
	for parentID != "" && depth <= maxChildDepth+1 {
		depth++
		parent, err := s.store.GetOperation(ctx, parentID)
		if errors.Is(err, storage.ErrNotFound) {
			break
		}
		if err != nil {
			return 0, err
		}
		parentID = parent.ParentOperationID
	}
	return depth, nil
}

// verifyFunc adapts the service's verifier to the enforcement callback. Unlike the
// agent loop, the invocation authorizer is not inside a workflow, so it runs the
// verifier directly under its own lease; a nil verifier yields a nil callback,
// which fails a required check closed.
func (s *InvocationService) verifyFunc(ctx context.Context, invocationID string) agent.RunVerify {
	if s.verifier == nil {
		return nil
	}
	return func(in agent.VerifierInput) (shadway.Verification, error) {
		in.OperationID = "inference:verify:invocation:" + invocationID
		return s.verifier.Verify(ctx, in)
	}
}

// deny records a lease-fenced terminal denial for an action the pipeline refused.
func (s *InvocationService) deny(ctx context.Context, inv storage.OperationInvocation, code string, at time.Time) (storage.OperationInvocation, error) {
	return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationDenied, code, at)
}

// reschedule returns the invocation to the queue for a later attempt without
// counting a failure. It is for a platform admission deferral, where nothing
// failed and the same key must re-admit after the window clears.
func (s *InvocationService) reschedule(ctx context.Context, inv storage.OperationInvocation, code string, at time.Time) (storage.OperationInvocation, error) {
	return s.store.RescheduleOperationInvocation(ctx, inv.ID, inv.LeaseToken, code, at)
}

// retryOrFail reschedules a transient failure for another attempt, or settles it
// failed once the attempt budget is spent so a permanently broken effect cannot
// spin forever. The lease already counted this attempt, so inv.Attempts includes
// it.
func (s *InvocationService) retryOrFail(ctx context.Context, inv storage.OperationInvocation, code string, now time.Time) (storage.OperationInvocation, error) {
	if inv.Attempts >= s.cfg.MaxAttempts {
		return s.store.SettleOperationInvocationFailed(ctx, inv.ID, inv.LeaseToken, storage.InvocationFailed, code, now)
	}
	return s.store.RescheduleOperationInvocation(ctx, inv.ID, inv.LeaseToken, code, now.Add(s.cfg.RetryBackoff))
}

// invocationExecutionKey is the deterministic idempotency key one invocation's
// effect runs under: exec:<task>:inv:<invocation_id>. The executor recovers the
// task id from it (see taskIDFromOperationID) and dedupes the effect on it, so a
// redrive resumes rather than re-authorizes.
func invocationExecutionKey(taskID, invocationID string) string {
	return "exec:" + taskID + ":inv:" + invocationID
}

// toolWithinBounds reports whether an action is inside the operation's manifest
// ceiling. Bounds carry the offered tools under the "tools" key. An operation that
// declares no manifest at all (the key absent) falls through to the full pipeline;
// one that declares an explicit empty manifest offers nothing, so every action is
// out of bounds. Malformed bounds are not a ceiling to trust, so they fall through
// to the pipeline, which is itself fail-closed on grant and gateway.
func toolWithinBounds(bounds []byte, action string) bool {
	if len(bounds) == 0 {
		return true
	}
	var env struct {
		Tools []string `json:"tools"`
	}
	if err := json.Unmarshal(bounds, &env); err != nil {
		return true
	}
	if env.Tools == nil {
		return true
	}
	for _, t := range env.Tools {
		if t == action {
			return true
		}
	}
	return false
}

// marshalResult stores an inline result's structured output and its provenance
// labels on the invocation row. The row is internal state; gating what of this may
// reach the live call against the counterparty is the release gate's job at delivery,
// not here.
func marshalResult(res shadway.Result) (result, labels []byte) {
	if len(res.Output) > 0 {
		result, _ = json.Marshal(res.Output)
	}
	if len(res.OutputLabels) > 0 {
		labels, _ = json.Marshal(res.OutputLabels)
	}
	return result, labels
}
