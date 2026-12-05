package phonebind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Command kinds the phone driver enqueues for the runner to execute against
// Retell, outside any transaction. A mutation only ever enqueues one of these; the
// provider call happens in Execute.
const (
	cmdStopCall        = "stop_call"
	cmdUpdateAuthority = "update_authority"
	cmdSpeakVerdict    = "speak_verdict"
)

// cmdDeliverInvocationResult is the operation-plane command that pushes a settled
// invocation's outcome into the live call. Its kind and payload are owned by the
// operation package, which enqueues it; the phone driver executes it here.
const cmdDeliverInvocationResult = operation.CmdDeliverInvocationResult

// analysisGrace is how long the driver waits for the call-analysis webhook after
// a call ends before reconciling by a poll. livePoll is the sparse cadence a
// still-live call is reconciled on when a poll is scheduled at all.
const (
	analysisGrace = 90 * time.Second
	livePoll      = 8 * time.Minute
	// liveSilence is how long a live call may go without a webhook before
	// the driver asks the provider. Every sign of life pushes it out, so a
	// healthy call is never polled; one whose end-of-call webhook was lost
	// or refused is found ended this long after its last word, instead of
	// leaving its job waiting forever.
	liveSilence = 2 * time.Minute
	// summaryWait is how long after a call ends a poll keeps waiting for Retell's
	// summary before settling without it. Once the call settles, a late analysis
	// webhook is ignored, so settling at the first poll would drop the summary
	// whenever Retell was a little slow to write it.
	summaryWait = 10 * time.Minute
)

// phaseWaitingChildren is the phase a call sits in after its media ends while child
// operations it started mid-call are still running. The operation stays running (not
// terminal) so its task is not woken until the last child settles.
const phaseWaitingChildren = "call_ended_waiting_children"

// OpDriver drives phone calls as durable event-mode operations. A call is placed
// by the provider's action; from there the driver advances it entirely through
// Retell's webhooks (Ingest), reconciliation polls for a missed webhook (Observe),
// and control-plane pushes (OnAuthorityChanged, OnCancel) whose provider calls run
// as enqueued commands (Execute). It holds no goroutine: the runtime wakes it.
type OpDriver struct {
	store    *storage.Store
	control  phone.LiveControl
	release  *LiveRelease
	input    *LiveInputDelivery
	manifest *toolManifest
	clock    shadway.Clock
}

// NewOpDriver builds the phone event driver over the app's store and the
// provider's live-call control surface. The manifest compiler is the same one the
// CallStore stamped the claim-time ceiling from, so a mid-call authority refresh
// re-advertises tools consistently. The declassification binding is injected later
// with SetLiveRelease, once the model-backed gate it needs is built.
func NewOpDriver(store *storage.Store, control phone.LiveControl, manifest *toolManifest, clock shadway.Clock) *OpDriver {
	return &OpDriver{store: store, control: control, manifest: manifest, clock: clock}
}

// SetInputDelivery injects the binding that opens an answered input need's sealed
// value and decides what the agent may voice. It is set after construction because
// it depends on the cipher, wired with the rest of the crypto. Until it is set, an
// input delivery command fails closed rather than leak an unopened value.
func (d *OpDriver) SetInputDelivery(i *LiveInputDelivery) { d.input = i }

// SetLiveRelease injects the controlled-declassification binding the delivery command
// uses to gate an invocation result before it reaches the counterparty. It is set
// after construction because the gate depends on the model registry, which is wired
// after the phone binding. Until it is set, a delivery command blocks rather than
// leak an ungated result.
func (d *OpDriver) SetLiveRelease(r *LiveRelease) { d.release = r }

var _ operation.EventDriver = (*OpDriver)(nil)
var _ operation.ChildSettledHook = (*OpDriver)(nil)

func (*OpDriver) Kind() string         { return phone.ActionCall }
func (*OpDriver) Mode() operation.Mode { return operation.ModeEvent }

// Ingest folds one Retell call event into the operation. It is deterministic and
// derived only from the event: a call reaches running on call_started, records a
// liveness note on transcript_updated, and settles on call_analyzed (or on a
// call_ended that never connected). A cancel already requested settles canceled
// rather than completed, so a stopped call reports the truth.
func (d *OpDriver) Ingest(ctx context.Context, m *operation.Mutation, ev shadway.ExternalEvent) error {
	if storage.OperationTerminal(m.Op().Status) {
		return nil
	}
	src := ev.ProviderEventID
	switch ev.Kind {
	case phone.KindCallStarted:
		if callEnded(m.Op().Phase) {
			// A redelivered start after the end: Retell retries webhooks out of
			// order. Moving the call back to connected would strand a call waiting
			// on its children, whose settle hook acts only in that phase.
			return nil
		}
		if err := m.Transition(ctx, storage.OpRunning, "connected", progressEvent(src, "call connected")); err != nil {
			return err
		}
		return m.ScheduleNextPoll(ctx, d.clock.Now().Add(liveSilence))

	case phone.KindTranscriptUpdated:
		// A liveness signal only; the transcript itself never enters an event.
		if err := m.Progress(ctx, "call in progress", progressEvent(src, "transcript advanced")); err != nil {
			return err
		}
		return m.ScheduleNextPoll(ctx, d.clock.Now().Add(liveSilence))

	case phone.KindCallEnded:
		if m.Op().CancelRequestedAt != nil {
			// A call told to stop has ended: settle canceled now rather than waiting
			// for an analysis that reflects a call we cut short.
			return m.Settle(ctx, storage.OpCanceled, "canceled", "the call was canceled", nil)
		}
		if m.Op().Phase == phaseWaitingChildren {
			// A redelivered end after the analysis: the call is already waiting on
			// its children and must not move back to ended.
			return nil
		}
		switch payloadStatus(ev) {
		case phone.StatusNotConnected:
			return d.settle(ctx, m, storage.OpFailed, "not_connected", "the call did not connect")
		case phone.StatusError:
			return d.settle(ctx, m, storage.OpFailed, "call_error", "the call failed")
		default:
			// Connected and ended. Live-only work (a lookup, a request for input) exists
			// only to continue a conversation that is now over: cancel it. Post-call-ok
			// work (a started child operation) is real work in flight and is left to
			// finish, keeping the operation open when the analysis settles below. Then
			// wait for the analysis, with a poll as the backstop if it never lands.
			if _, err := d.store.CancelLiveOnlyInvocations(ctx, m.Op().ID, "call_ended", d.clock.Now().UTC()); err != nil {
				return err
			}
			if err := m.Transition(ctx, storage.OpRunning, "ended", progressEvent(src, "call ended")); err != nil {
				return err
			}
			return m.ScheduleNextPoll(ctx, d.clock.Now().Add(analysisGrace))
		}

	case phone.KindCallAnalyzed:
		facts, err := d.completionFacts(ctx, payloadSummary(ev), m.Op().ExecutionKey)
		if err != nil {
			return err
		}
		var evidence []string
		if len(facts) > 0 {
			if err := m.RecordFacts(ctx, facts); err != nil {
				return err
			}
			// The call's record is what shows what was said, so the job may
			// cite the call itself to settle the steps it answered.
			evidence = []string{callEvidenceRef(m.Op().ExecutionKey)}
		}
		return d.settleCompletedOrWait(ctx, m, evidence...)
	}
	return nil
}

// settleCompletedOrWait settles a completed call, unless it has open child operations
// still running. A call that started durable work mid-conversation (a browser run)
// stays open in phaseWaitingChildren after its media ends, so its task is not woken
// until that work resolves; OnChildSettled settles it when the last child does. A
// pending cancel still settles canceled at once, and the children cascade-cancel.
func (d *OpDriver) settleCompletedOrWait(ctx context.Context, m *operation.Mutation, evidence ...string) error {
	if m.Op().CancelRequestedAt != nil {
		return m.Settle(ctx, storage.OpCanceled, "canceled", "the call was canceled", nil)
	}
	open, err := d.store.CountOpenChildInvocations(ctx, m.Op().ID)
	if err != nil {
		return err
	}
	if open > 0 {
		return m.Transition(ctx, storage.OpRunning, phaseWaitingChildren)
	}
	return m.SettleWithEvidence(ctx, storage.OpCompleted, "", "the call completed", nil, evidence)
}

// callEnded reports whether a call's phase is past its media ending, so a late
// lifecycle webhook can't move it backwards.
func callEnded(phase string) bool { return phase == "ended" || phase == phaseWaitingChildren }

// callEvidenceRef names a call's kept record and transcript as evidence.
func callEvidenceRef(callKey string) string { return "phone-call:" + callKey }

// OnChildSettled settles a call that outlived its media to wait for child operations,
// once the last one resolves. While the call is still live it does nothing: the
// invocation fold already delivered the child's outcome into the conversation. It
// acts only in phaseWaitingChildren, so a child that settles mid-call never settles
// the call.
func (d *OpDriver) OnChildSettled(ctx context.Context, m *operation.Mutation, _ storage.Operation) error {
	if m.Op().Phase != phaseWaitingChildren {
		return nil
	}
	open, err := d.store.CountOpenChildInvocations(ctx, m.Op().ID)
	if err != nil {
		return err
	}
	if open > 0 {
		return nil
	}
	return d.settle(ctx, m, storage.OpCompleted, "", "the call completed")
}

// Observe reconciles a call whose expected webhook never arrived. The runner
// leased the operation, so Observe mutates through the fenced Handle: it reads the
// call from Retell and settles it, or reschedules a sparse poll while it is still
// live. A cancel already requested settles canceled.
func (d *OpDriver) Observe(ctx context.Context, h *operation.Handle) error {
	callID, err := d.providerCallID(ctx, h.Op())
	if err != nil {
		return err
	}
	if callID == "" {
		// The call never got an id: nothing to reconcile against. Settle
		// indeterminate rather than guess, so the parent decides honestly.
		return h.Settle(ctx, storage.OpIndeterminate, "call_unplaced", "the call was never confirmed placed", nil)
	}
	call, err := d.control.GetCall(ctx, callID)
	if err != nil {
		if d.control.NotFound(err) {
			return h.Settle(ctx, storage.OpIndeterminate, "call_not_found", "the call is no longer known to the provider", nil)
		}
		if d.control.Indeterminate(err) {
			// A transient read failure: try again on the next sweep rather than settle.
			return h.ScheduleNextPoll(ctx, d.clock.Now().Add(analysisGrace))
		}
		return err
	}

	switch call.Status {
	case phone.StatusEnded:
		complete, err := d.recordCompletion(ctx, h, call)
		if err != nil {
			return err
		}
		if !complete {
			return h.ScheduleNextPoll(ctx, d.clock.Now().Add(analysisGrace))
		}
		if h.Op().CancelRequestedAt != nil {
			return h.Settle(ctx, storage.OpCanceled, "canceled", "the call was canceled", nil)
		}
		if call.Summary == "" && d.clock.Now().Sub(time.UnixMilli(*call.EndTimestamp)) < summaryWait {
			// Retell hasn't written the summary yet. Settling now would lose it for
			// good, so look again shortly; the analysis webhook may settle it first.
			return h.ScheduleNextPoll(ctx, d.clock.Now().Add(analysisGrace))
		}
		if call.Summary != "" {
			if err := h.Transition(ctx, storage.OpRunning, "ended"); err != nil {
				return err
			}
		}
		// The job reads the same record a webhook would have given it: the
		// summary and what was said, with the call as its evidence.
		facts, err := d.completionFacts(ctx, call.Summary, h.Op().ExecutionKey)
		if err != nil {
			return err
		}
		var evidence []string
		if len(facts) > 0 {
			if err := h.RecordFacts(ctx, facts); err != nil {
				return err
			}
			evidence = []string{callEvidenceRef(h.Op().ExecutionKey)}
		}
		// A call that started child operations mid-conversation stays open until they
		// resolve, so a missed-webhook reconciliation does not settle it out from under
		// work still in flight; OnChildSettled settles it when the last child does.
		open, err := d.store.CountOpenChildInvocations(ctx, h.Op().ID)
		if err != nil {
			return err
		}
		if open > 0 {
			return h.Transition(ctx, storage.OpRunning, phaseWaitingChildren)
		}
		return h.SettleWithEvidence(ctx, storage.OpCompleted, "", "the call completed", nil, evidence)
	case phone.StatusNotConnected:
		return h.Settle(ctx, storage.OpFailed, "not_connected", "the call did not connect", nil)
	case phone.StatusError:
		complete, err := d.recordCompletion(ctx, h, call)
		if err != nil {
			return err
		}
		if !complete {
			return h.ScheduleNextPoll(ctx, d.clock.Now().Add(analysisGrace))
		}
		return h.Settle(ctx, storage.OpFailed, "call_error", "the call failed", nil)
	default:
		// Still live: reconcile again later, sparsely.
		return h.ScheduleNextPoll(ctx, d.clock.Now().Add(livePoll))
	}
}

func (d *OpDriver) recordCompletion(ctx context.Context, h *operation.Handle, call phone.Call) (bool, error) {
	if call.StartTimestamp == nil || call.EndTimestamp == nil || call.DurationMs == nil {
		return false, nil
	}
	pc, err := d.store.GetPhoneCallByProviderID(ctx, call.ID)
	if err != nil {
		return false, err
	}
	if err := d.store.RecordPhoneCompletion(ctx, pc, h.Op(), storage.PhoneCompletion{
		StartTimestampMillis: *call.StartTimestamp,
		EndTimestampMillis:   *call.EndTimestamp,
		DurationMillis:       *call.DurationMs,
		CostCents:            call.ProviderCostCents,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// OnAuthorityChanged enqueues a command to push the refreshed authority onto the
// live call. The command carries the new bounds; Execute turns them into the
// vendor update. A newer push supersedes an older one still waiting to send.
func (d *OpDriver) OnAuthorityChanged(ctx context.Context, m *operation.Mutation, auth operation.Authority) error {
	// The granted namespaces cannot widen mid-call, so the refreshed manifest is the
	// claim-time ceiling re-filtered by the new prohibitions. Nothing was advertised
	// at claim (no stamped ceiling) stays advertised as nothing.
	tools := d.manifest.filter(boundsTools(m.Op().Bounds), auth.Prohibitions)
	payload, err := json.Marshal(authorityPayload{
		Prohibitions: auth.Prohibitions, MaxSpendMinor: auth.MaxSpendMinor, Tools: tools,
	})
	if err != nil {
		return fmt.Errorf("phonebind: marshal authority payload: %w", err)
	}
	if err := m.EnqueueCommand(ctx, cmdUpdateAuthority, auth.Version, payload); err != nil {
		return err
	}
	return m.SupersedeCommands(ctx, cmdUpdateAuthority, auth.Version)
}

// OnCancel enqueues the stop-call command. Settlement follows from the call_ended
// webhook (or a poll) observing the cancel request, so the stop and the terminal
// transition stay decoupled.
func (d *OpDriver) OnCancel(ctx context.Context, m *operation.Mutation, reason string) error {
	payload, err := json.Marshal(cancelPayload{Reason: reason})
	if err != nil {
		return fmt.Errorf("phonebind: marshal cancel payload: %w", err)
	}
	return m.EnqueueCommand(ctx, cmdStopCall, 0, payload)
}

// OnNeedAnswered pushes a resolved need onto the live call so the agent hears it on
// its next turn. A commitment need speaks its verdict; an input need injects the
// value the principal supplied (governed by the input-delivery policy). An approval
// need drives nothing here: its parked invocation is resumed by the operation
// service's fold, and the eventual result is delivered through the invocation path.
// Each push is enqueued under a deterministic id, so answering the same need twice
// does not push twice.
func (d *OpDriver) OnNeedAnswered(ctx context.Context, m *operation.Mutation, need storage.OperationNeed, approved bool) error {
	switch need.Kind {
	case storage.NeedCommitment:
		// The need's question is the agent's own summary of the commitment. The
		// verdict carries it, because by the time it is spoken the call may be
		// holding another commitment, and an unnamed approval reads as covering both.
		payload, err := json.Marshal(verdictPayload{Approved: approved, Summary: need.Question})
		if err != nil {
			return fmt.Errorf("phonebind: marshal verdict payload: %w", err)
		}
		seq := 0
		if need.EffectIndex != nil {
			seq = *need.EffectIndex
		}
		return m.EnqueueCommand(ctx, cmdSpeakVerdict, seq, payload)
	case storage.NeedInput:
		payload, err := json.Marshal(deliverInputPayload{NeedID: need.ID})
		if err != nil {
			return fmt.Errorf("phonebind: marshal input payload: %w", err)
		}
		return m.EnqueueCommandWithID(ctx, cmdDeliverInput+":"+need.ID, cmdDeliverInput, payload)
	default:
		return nil
	}
}

// Execute runs one enqueued command against Retell, idempotently. A call that
// already ended (NotFound) is the desired end state for a stop and a no-op for an
// authority push, so both treat it as success. An operation whose call has no id
// yet has nothing to act on.
func (d *OpDriver) Execute(ctx context.Context, cmd operation.Command) error {
	op, err := d.store.GetOperation(ctx, cmd.OperationID)
	if err != nil {
		return err
	}
	callID, err := d.providerCallID(ctx, op)
	if err != nil {
		return err
	}
	if callID == "" {
		return nil
	}
	switch cmd.Kind {
	case cmdStopCall:
		if err := d.control.StopCall(ctx, callID); err != nil && !d.control.NotFound(err) {
			return err
		}
		return nil
	case cmdUpdateAuthority:
		var p authorityPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return fmt.Errorf("phonebind: decode authority payload: %w", err)
		}
		if err := d.control.UpdateLiveCall(ctx, callID, d.liveUpdateFor(p)); err != nil && !d.control.NotFound(err) {
			return err
		}
		return nil
	case cmdSpeakVerdict:
		var p verdictPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return fmt.Errorf("phonebind: decode verdict payload: %w", err)
		}
		if err := d.control.UpdateLiveCall(ctx, callID, verdictUpdate(p.Approved, p.Summary)); err != nil && !d.control.NotFound(err) {
			return err
		}
		return nil
	case cmdDeliverInvocationResult:
		return d.deliverInvocationResult(ctx, callID, op.TaskID, cmd.Payload)
	case cmdDeliverInput:
		return d.deliverInput(ctx, op, callID, cmd.Payload)
	default:
		return fmt.Errorf("phonebind: unknown command kind %q", cmd.Kind)
	}
}

// deliverInvocationResult pushes a settled invocation's outcome into the live call.
// It declassifies a completed result through the release gate first — releasing
// only the minimal fact the counterparty may hear, deriving it privately when the
// raw result is restricted — so a gate failure retries with nothing claimed. It then
// claims the delivery: the claim is write-once, so if the ingress fast path already
// returned the result synchronously this stands down and nothing is spoken twice.
// When the push into the call fails, it gives the claim back and returns the error,
// so the runner retries instead of counting an undelivered answer as delivered. A
// push that timed out may have landed anyway, so a retry can repeat it; the agent
// hearing an answer twice is a far smaller harm than the caller never getting it.
func (d *OpDriver) deliverInvocationResult(ctx context.Context, callID, taskID string, payload []byte) error {
	var p operation.DeliverInvocationPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("phonebind: decode delivery payload: %w", err)
	}
	inv, err := d.store.GetOperationInvocation(ctx, p.InvocationID)
	if err != nil {
		return err
	}
	if inv.DeliveredAt != nil {
		// The ingress path already delivered this result synchronously. Nothing to push.
		return nil
	}
	update, err := d.invocationUpdate(ctx, inv, taskID)
	if err != nil {
		return err
	}
	at := d.clock.Now().UTC()
	if _, claimed, err := d.store.ClaimInvocationDelivery(ctx, inv.ID, at); err != nil || !claimed {
		return err
	}
	if err := d.control.UpdateLiveCall(ctx, callID, update); err != nil && !d.control.NotFound(err) {
		if rerr := d.store.ReleaseInvocationDelivery(ctx, inv.ID, at); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	return nil
}

// deliverInput pushes an answered input need's value into the live call. It opens
// the sealed one-shot the principal supplied, refuses to voice a recognized secret,
// injects the value (or the refusal), and only then consumes the sealed value, so a
// delivery that fails before injection retries rather than losing it. A call that
// already ended (NotFound) still consumes the value, so a secret never lingers.
func (d *OpDriver) deliverInput(ctx context.Context, op storage.Operation, callID string, payload []byte) error {
	if d.input == nil {
		// The input-delivery binding is not wired: fail closed rather than leak.
		return fmt.Errorf("phonebind: input delivery not wired")
	}
	var p deliverInputPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return fmt.Errorf("phonebind: decode input payload: %w", err)
	}
	need, err := d.store.GetOperationNeed(ctx, p.NeedID)
	if err != nil {
		return err
	}
	dec, err := d.input.Resolve(ctx, need)
	if err != nil {
		return err
	}
	if dec.hadSealed {
		// The agent is about to hear a private value and may say it aloud: from
		// here the call's words and audio hold it, so neither is kept.
		if err := d.store.MarkCallSensitive(ctx, op.ExecutionKey); err != nil {
			return err
		}
	}
	if err := d.control.UpdateLiveCall(ctx, callID, phone.LiveUpdate{
		AdditionalContext: dec.say, TriggerResponse: true,
	}); err != nil && !d.control.NotFound(err) {
		return err
	}
	if dec.hadSealed {
		return d.input.Consume(ctx, p.NeedID)
	}
	return nil
}

// invocationUpdate compiles a settled invocation into the context injected on the
// live call. A completed result is declassified through the release gate — the async
// path may derive, so a restricted result yields a minimal fact rather than a block —
// and only that fact is injected. A denial or failure asks the agent to say so
// plainly. Every outcome triggers a response so the agent acts on it now.
func (d *OpDriver) invocationUpdate(ctx context.Context, inv storage.OperationInvocation, taskID string) (phone.LiveUpdate, error) {
	context, err := d.invocationContext(ctx, inv, taskID)
	if err != nil {
		return phone.LiveUpdate{}, err
	}
	return phone.LiveUpdate{AdditionalContext: context, TriggerResponse: true}, nil
}

// invocationContext builds the line of context the agent hears for a settled
// invocation. For a completed result it runs the declassification gate and injects
// only the released fact, never the raw result. Every line names what it answers,
// since results land asynchronously and the agent may have several lookups out.
func (d *OpDriver) invocationContext(ctx context.Context, inv storage.OperationInvocation, taskID string) (string, error) {
	about := invocationAbout(inv)
	switch inv.Status {
	case storage.InvocationCompleted:
		if d.release == nil {
			// The gate is not wired: fail closed rather than inject an ungated result.
			return fmt.Sprintf("You looked up %s, but it's not something I can share on this call.", about), nil
		}
		dec, err := d.release.Resolve(ctx, inv, taskID, true)
		if err != nil {
			return "", err
		}
		if dec.Outcome != release.OutcomeReleased || len(dec.Fact) == 0 {
			return fmt.Sprintf("You looked up %s. There is nothing about it you can share on this call.", about), nil
		}
		fact, err := json.Marshal(dec.Fact)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Here is the answer to %s, which you may share with the caller: %s", about, fact), nil
	case storage.InvocationDenied:
		return fmt.Sprintf("Your request for %s was not permitted. Let the caller know you can't do that on this call.", about), nil
	default:
		return fmt.Sprintf("Your request for %s didn't go through. Let the caller know you hit a problem and could not complete it.", about), nil
	}
}

// invocationAbout names what an invocation answers, quoted: the question the agent
// declared for it, or the action it ran when it declared none.
func invocationAbout(inv storage.OperationInvocation) string {
	var use release.Purpose
	if len(inv.Use) > 0 {
		_ = json.Unmarshal(inv.Use, &use)
	}
	return quoted(use.Question, strconv.Quote(inv.ActionName))
}

// quoted quotes the question a pushed line answers, or returns otherwise when
// there is none.
func quoted(question, otherwise string) string {
	if q := strings.TrimSpace(question); q != "" {
		return strconv.Quote(q)
	}
	return otherwise
}

// settle drives a terminal transition, honoring a pending cancel: a call told to
// stop reports canceled, not completed, even when the provider reports a clean end.
func (d *OpDriver) settle(ctx context.Context, m *operation.Mutation, status, code, summary string) error {
	if m.Op().CancelRequestedAt != nil && status == storage.OpCompleted {
		return m.Settle(ctx, storage.OpCanceled, "canceled", "the call was canceled", nil)
	}
	return m.Settle(ctx, status, code, summary, nil)
}

// providerCallID resolves the Retell call id for an operation from its phone_calls
// row (keyed by the operation's execution key). An empty id means the call was
// never confirmed placed.
func (d *OpDriver) providerCallID(ctx context.Context, op storage.Operation) (string, error) {
	pc, err := d.store.GetPhoneCall(ctx, op.ExecutionKey)
	if err != nil {
		return "", fmt.Errorf("phonebind: resolve call id for %s: %w", op.ID, err)
	}
	return pc.ProviderCallID, nil
}

// authorityPayload and cancelPayload are the command payloads the driver enqueues
// and reads back in Execute.
type authorityPayload struct {
	Prohibitions  []string `json:"prohibitions,omitempty"`
	MaxSpendMinor int64    `json:"max_spend_minor,omitempty"`
	// Tools is the refreshed tool ceiling to re-advertise, already narrowed to the
	// new prohibitions. Carried by name so Execute renders the manifest the same way
	// the placement did, without recomputing scope.
	Tools []string `json:"tools,omitempty"`
}

type cancelPayload struct {
	Reason string `json:"reason,omitempty"`
}

// verdictPayload carries a resolved commitment decision to the speak-verdict
// command, with the summary of the commitment it decides. Summary is empty on
// commands enqueued before verdicts named their commitment.
type verdictPayload struct {
	Approved bool   `json:"approved"`
	Summary  string `json:"summary,omitempty"`
}

// The context injected for a verdict that names no commitment, kept for
// commands enqueued before verdicts did. The call record still reads these
// back, but only where a single commitment was waiting.
const (
	verdictApprovedContext = "The commitment you asked about was approved. You may proceed and state it."
	verdictDeclinedContext = "The commitment you asked about was not approved. Decline it politely and continue without agreeing to it."
)

// verdictContext is the line the agent hears when a held commitment is decided.
// It names the commitment, since another may be waiting by the time it lands,
// and the call record matches an approval back to its commitment by this text.
func verdictContext(approved bool, summary string) string {
	switch {
	case summary == "" && approved:
		return verdictApprovedContext
	case summary == "":
		return verdictDeclinedContext
	case approved:
		return fmt.Sprintf("The commitment you asked about, %q, was approved. You may proceed and state it. "+
			"This approval covers only that commitment; anything else you asked about is still waiting.", summary)
	default:
		return fmt.Sprintf("The commitment you asked about, %q, was not approved. "+
			"Decline it politely and continue without agreeing to it.", summary)
	}
}

// verdictUpdate compiles a commitment decision into a live-call update that asks the
// agent to act on it now: proceed on an approval, decline politely on a denial.
func verdictUpdate(approved bool, summary string) phone.LiveUpdate {
	return phone.LiveUpdate{AdditionalContext: verdictContext(approved, summary), TriggerResponse: true}
}

// liveUpdateFor compiles an authority push into the vendor update, mirroring the
// call-context projection the placement built: bounded dynamic variables plus a
// short note asking the agent to acknowledge the change on its next turn.
func (d *OpDriver) liveUpdateFor(p authorityPayload) phone.LiveUpdate {
	vars := map[string]string{}
	if len(p.Prohibitions) > 0 {
		vars["prohibitions"] = strings.Join(p.Prohibitions, "; ")
	}
	if p.MaxSpendMinor > 0 {
		vars["max_spend_minor"] = strconv.FormatInt(p.MaxSpendMinor, 10)
	}
	if manifest := d.manifest.render(p.Tools); manifest != "" {
		vars["shadway_tool_manifest"] = manifest
	}
	return phone.LiveUpdate{
		DynamicVariables:  vars,
		AdditionalContext: "Your operating limits were updated. Honor the new limits from now on.",
		TriggerResponse:   false,
	}
}

// progressEvent builds a deduped, non-waking progress event for the operation log.
func progressEvent(sourceID, note string) storage.OpEventWrite {
	data, _ := json.Marshal(map[string]string{"note": note})
	return storage.OpEventWrite{Kind: "operation.progress", Data: data, SourceID: sourceID}
}

func payloadStatus(ev shadway.ExternalEvent) string {
	s, _ := ev.Payload["status"].(string)
	return s
}

func payloadSummary(ev shadway.ExternalEvent) string {
	s, _ := ev.Payload["summary"].(string)
	return s
}

// completionFacts is what a finished call tells its job: the provider's
// summary and the transcript. The summary is the vendor's paraphrase and
// drops answers (on production it left out "can you hear me clearly? Yes",
// and the job, seeing only the summary, set out to call again), so what was
// said comes with it.
func (d *OpDriver) completionFacts(ctx context.Context, summary, callKey string) ([]string, error) {
	var facts []string
	if summary != "" {
		facts = append(facts, "call summary (untrusted): "+summary)
	}
	transcript, err := d.transcriptFact(ctx, callKey)
	if err != nil {
		return nil, err
	}
	if transcript != "" {
		facts = append(facts, transcript)
	}
	return facts, nil
}

// maxTranscriptFactBytes bounds the transcript a job reads back. A long call
// keeps its end, where answers and outcomes land.
const maxTranscriptFactBytes = 6000

// transcriptFact renders a call's kept transcript as one finding: each turn
// as "Shadway:" or "Them:" and its words. A turn withheld for a protected
// value stays withheld. It is "" when no transcript was kept.
func (d *OpDriver) transcriptFact(ctx context.Context, callKey string) (string, error) {
	t, err := d.store.GetCallTranscript(ctx, callKey)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, item := range t.Items {
		if item.Kind != storage.CallItemSpeech {
			continue
		}
		who := "Them"
		if item.Speaker == "shadway" {
			who = "Shadway"
		}
		text := strings.TrimSpace(item.Text)
		if item.Withheld {
			text = "[withheld]"
		}
		if text == "" {
			continue
		}
		fmt.Fprintf(&b, " %s: %s", who, text)
	}
	lines := strings.TrimSpace(b.String())
	if lines == "" {
		return "", nil
	}
	if len(lines) > maxTranscriptFactBytes {
		lines = "..." + lines[len(lines)-maxTranscriptFactBytes:]
	}
	return "call transcript (untrusted): " + lines, nil
}
