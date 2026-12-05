package operation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// effectLeaseTTL backstops a request-class capacity lease an operation effect takes
// if the driver crashes between admission and the effect settling. The reaper
// reclaims it then, so it is a coarse ceiling, not a tuned value.
const effectLeaseTTL = 15 * time.Minute

// Operation wake kinds. These are the runtime-internal signal kinds a driver
// raises for the parent. Terminal kinds satisfy a ContinuationOperation wait;
// the need and blocked kinds wake the parent with the wait still open.
const (
	WakeCompleted        = "operation.completed"
	WakeFailed           = "operation.failed"
	WakeCanceled         = "operation.canceled"
	WakeIndeterminate    = "operation.indeterminate"
	WakeInputRequired    = "operation.input_required"
	WakeApprovalRequired = "operation.approval_required"
	WakeBlocked          = "operation.blocked"
)

// WakeTerminal reports whether a wake kind means the operation reached a resting
// state. The parent's continuation is satisfied only by a terminal wake.
func WakeTerminal(kind string) bool {
	switch kind {
	case WakeCompleted, WakeFailed, WakeCanceled, WakeIndeterminate:
		return true
	default:
		return false
	}
}

// wakeKindForStatus maps a status a driver settles or parks at to its wake kind.
func wakeKindForStatus(status string) string {
	switch status {
	case storage.OpCompleted:
		return WakeCompleted
	case storage.OpFailed:
		return WakeFailed
	case storage.OpCanceled:
		return WakeCanceled
	case storage.OpIndeterminate:
		return WakeIndeterminate
	case storage.OpWaitingInput:
		return WakeInputRequired
	case storage.OpWaitingApproval:
		return WakeApprovalRequired
	default:
		return WakeBlocked
	}
}

// Handle is a loop driver's fenced view of one leased operation. Every mutation
// carries the lease token, so a driver that lost its lease to a takeover gets
// storage.ErrLeaseLost and abandons the operation to its successor. The Handle
// caches the latest operation row so a driver reads current state without a
// round trip; the cache is refreshed on every mutation the store echoes back.
type Handle struct {
	store       *storage.Store
	guard       TaskGuard
	effectGuard *Guard
	admission   *admission.Controller
	clock       shadway.Clock
	token       string
	op          storage.Operation
}

// Op returns the cached operation row.
func (h *Handle) Op() storage.Operation { return h.op }

// Version returns the operation's current state version.
func (h *Handle) Version() int64 { return h.op.StateVersion }

// GuardEnabled reports whether a deterministic effect guard is wired. A driver
// consults it to decide between the guarded ProposeEffect path and the pre-authorized
// ClaimEffect path, so a deployment with no guard configured keeps dispatching rather
// than failing every consequential act closed.
func (h *Handle) GuardEnabled() bool { return h.effectGuard != nil }

// Stopped reports whether a durable cancel has been requested. A loop driver
// checks it before each effect and settles when it is true.
func (h *Handle) Stopped() bool { return h.op.CancelRequestedAt != nil }

// Reload refreshes the cached operation row from storage.
func (h *Handle) Reload(ctx context.Context) error {
	op, err := h.store.GetOperation(ctx, h.op.ID)
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// Authority consults the task guard for the live authority to act under. With no
// guard wired it falls back to the claim-time snapshot, which reports runnable
// because nothing can say otherwise.
func (h *Handle) Authority(ctx context.Context) (Authority, error) {
	if h.guard == nil {
		return Authority{Runnable: true, Prohibitions: h.op.Prohibitions, MaxSpendMinor: h.op.MaxSpendMinor}, nil
	}
	return h.guard.Check(ctx, h.op.TaskID)
}

func (h *Handle) fence() storage.OpFence { return storage.OpFence{Token: h.token} }

// Transition advances the operation status and optional phase, appending any
// events in the same fenced write. Passing the current status with a new phase
// records progress without a status change.
func (h *Handle) Transition(ctx context.Context, status, phase string, events ...storage.OpEventWrite) error {
	adv := storage.OpAdvance{Status: status, Events: events}
	if phase != "" {
		adv.Phase = &phase
	}
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), adv)
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// RecordFacts replaces the findings the parent job reads, under the fence.
func (h *Handle) RecordFacts(ctx context.Context, facts []string) error {
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{Facts: facts, SetFacts: true})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// Progress records a short summary and optional events without changing status.
func (h *Handle) Progress(ctx context.Context, summary string, events ...storage.OpEventWrite) error {
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{
		ProgressSummary: &summary, Events: events,
	})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// ClaimEffect reserves budget and claims one effect before dispatch. The bool is
// false when the effect carried spend the mandate could not reserve, in which
// case nothing was written and the driver must not dispatch. Claiming, not
// dispatching, consumes the step count.
func (h *Handle) ClaimEffect(ctx context.Context, p EffectProposal) (storage.OperationEffect, bool, time.Time, error) {
	retryAt, denied, err := h.admitPlatform(ctx, p)
	if err != nil {
		return storage.OperationEffect{}, false, time.Time{}, err
	}
	if !retryAt.IsZero() {
		// Platform admission deferred: nothing claimed, no budget consumed. The driver
		// waits and re-proposes the same effect.
		return storage.OperationEffect{}, false, retryAt, nil
	}
	if denied {
		// A hard platform limit refuses the effect. It is not claimed, so the driver
		// treats it as it would an unreservable one.
		return storage.OperationEffect{}, false, time.Time{}, nil
	}
	claim := storage.EffectClaim{
		Kind: p.Kind, Params: p.Params, Consequence: p.Consequence,
		AmountMinor: p.AmountMinor, Status: p.initialEffectStatus(),
		Event: storage.OpEventWrite{Kind: "effect.claimed", Data: effectData(p.Kind, p.initialEffectStatus())},
	}
	if p.Progress != "" {
		claim.ProgressSummary = &p.Progress
	}
	op, eff, ok, err := h.store.ClaimOperationEffect(ctx, h.op.ID, h.fence(), claim)
	if err != nil {
		return storage.OperationEffect{}, false, time.Time{}, err
	}
	if ok {
		h.op = op
	}
	return eff, ok, time.Time{}, nil
}

// admitPlatform runs the platform rate and capacity decision for the effect this
// operation is about to claim. It runs after the guard but before any claim, so a
// Defer produces no effect row and consumes no operation budget. A non-zero retry
// time is a deferral to wait out; denied is a hard platform refusal; a nil
// controller admits everything. Entitlement is the parent task's concern and is not
// re-checked here.
func (h *Handle) admitPlatform(ctx context.Context, p EffectProposal) (retryAt time.Time, denied bool, err error) {
	if h.admission == nil {
		return time.Time{}, false, nil
	}
	now := h.clock.Now()
	req := admission.Request{
		OrgID: h.op.OrgID, Mode: h.op.Mode, Plane: admission.PlaneEffect,
		Resource: h.op.Kind, Scopes: []admission.Scope{{Kind: admission.ScopeOrg, ID: h.op.OrgID}},
		OperationID: h.op.ID, Now: now,
	}
	adReq := storage.OperationEffectAdmitRequest{
		OperationID: h.op.ID, EffectIndex: int64(h.op.EffectsClaimed), OrgID: h.op.OrgID, Mode: h.op.Mode,
		WorkflowID: h.op.ID, Now: now,
	}
	plan, err := h.admission.PlanEffect(ctx, req, admission.LeaseRequest, effectLeaseTTL)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("operation: plan effect admission %s: %w", h.op.ID, err)
	}
	adm, err := h.store.AdmitOperationEffect(ctx, adReq, plan)
	if errors.Is(err, storage.ErrStalePolicy) {
		h.admission.Invalidate(h.op.OrgID, h.op.Mode)
		if plan, err = h.admission.PlanEffect(ctx, req, admission.LeaseRequest, effectLeaseTTL); err != nil {
			return time.Time{}, false, fmt.Errorf("operation: replan effect admission %s: %w", h.op.ID, err)
		}
		adm, err = h.store.AdmitOperationEffect(ctx, adReq, plan)
	}
	if err != nil {
		return time.Time{}, false, err
	}
	switch adm.Verdict {
	case admission.VerdictDefer:
		return adm.RetryAt, false, nil
	case admission.VerdictDeny:
		return time.Time{}, true, nil
	default:
		return time.Time{}, false, nil
	}
}

// DeferReDrive parks this operation until retryAt without consuming any budget or
// changing its status: it sets the lease to expire then, so the runner re-leases and
// re-drives at that time and the driver re-proposes the same effect. The parent is
// not woken, because a platform deferral is transient pressure, not a state the
// operation is waiting on.
func (h *Handle) DeferReDrive(ctx context.Context, retryAt time.Time) error {
	return h.store.RenewOperationLease(ctx, h.op.ID, h.token, retryAt.UTC())
}

// ParkForChild parks this operation until a child it placed settles. The
// child's settle wakes it at once (Service.RouteChildSettled); backstop is
// when the sweep re-drives it anyway, in case that wake is lost. The caller
// must return from Drive straight after: the lease is released, so any later
// write through this handle fails as lease lost.
func (h *Handle) ParkForChild(ctx context.Context, backstop time.Time) error {
	return h.store.ParkOperationLease(ctx, h.op.ID, h.token, backstop.UTC())
}

// MarkDispatching records that an authorized effect is about to be dispatched, so
// a crash mid-dispatch is reconciled rather than repeated. It does not change the
// operation status.
func (h *Handle) MarkDispatching(ctx context.Context, effectIndex int) error {
	_, err := h.store.MarkOperationEffectDispatching(ctx, h.op.ID, h.fence(), effectIndex, h.clock.Now().UTC())
	return err
}

// SettleEffect records an effect's outcome and its money movement. Applied
// commits the reserved amount, not_applied releases it, unknown keeps it until
// reconciliation.
func (h *Handle) SettleEffect(ctx context.Context, st storage.EffectSettle) error {
	if st.Event.Kind == "" {
		st.Event = storage.OpEventWrite{Kind: "effect.settled", Data: effectData(st.Status, st.Resolution)}
	}
	op, _, err := h.store.SettleOperationEffect(ctx, h.op.ID, h.fence(), st)
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// Park moves the operation to a non-terminal waiting status and wakes the parent,
// keeping the operation open. It releases the lease so the runner stops driving
// until the operation is resumed. A driver uses it for waiting_input,
// waiting_approval, and blocked.
func (h *Handle) Park(ctx context.Context, status, summary string) error {
	kind := wakeKindForStatus(status)
	ev := storage.OpEventWrite{
		Kind: kind, ParentWake: true,
		Data: wakeData(h.op.ID, kind, status, "", summary),
	}
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{
		Status: status, ProgressSummary: &summary, ReleaseLease: true,
		Events: []storage.OpEventWrite{ev},
	})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// ProposeEffect runs the deterministic guard on one proposed effect and records the
// ruling as a claimed effect, driving the operation accordingly. It is the single
// entry a driver uses for a consequential interaction: an allow returns an
// authorized effect the driver may dispatch; a pause claims the effect, opens the
// need gating it, and parks the operation waiting for a decision; a deny records a
// denied effect for the reasoner and dispatches nothing. Claiming consumes step
// budget for every ruling, so a stream of denials cannot dodge the cap. The returned
// decision is what the driver branches on; the effect index links a follow-up.
func (h *Handle) ProposeEffect(ctx context.Context, p EffectProposal) (storage.OperationEffect, EffectDecision, error) {
	if h.effectGuard == nil {
		return storage.OperationEffect{}, EffectDecision{}, fmt.Errorf("operation: no effect guard wired for kind %q", h.op.Kind)
	}
	dec := h.effectGuard.Assess(ctx, h.op, p)
	if !dec.DeferUntil.IsZero() {
		// A workspace rule holds the effect until a time it allows. Nothing
		// is claimed; the driver re-proposes it then.
		if dec.Rule != nil {
			if err := h.store.RecordRuleDecision(ctx, h.op.OrgID, h.op.Mode, storage.RuleDecision{
				RuleID: dec.Rule.ID, TaskID: h.op.TaskID, OperationID: h.op.ID, Outcome: storage.RuleHeld, Summary: effectQuestion(p, dec),
			}); err != nil {
				return storage.OperationEffect{}, EffectDecision{}, err
			}
		}
		return storage.OperationEffect{}, dec, nil
	}
	switch dec.Verdict {
	case shadway.Deny:
		eff, _, err := h.claimGuarded(ctx, p, dec, storage.EffectDenied, 0)
		if err == nil && dec.Rule != nil {
			idx := int32(eff.EffectIndex)
			err = h.store.RecordRuleDecision(ctx, h.op.OrgID, h.op.Mode, storage.RuleDecision{
				RuleID: dec.Rule.ID, TaskID: h.op.TaskID, OperationID: h.op.ID, EffectIndex: &idx,
				Outcome: storage.RuleRefused, Summary: effectQuestion(p, dec),
			})
		}
		return eff, dec, err
	case shadway.Pause:
		eff, ok, err := h.claimGuarded(ctx, p, dec, storage.EffectClaimed, p.AmountMinor)
		if err != nil {
			return eff, dec, err
		}
		if !ok {
			return h.denyForBudget(ctx, p, eff.GuardReason)
		}
		idx := eff.EffectIndex
		if _, err := h.openNeed(ctx, needStatusFor(dec.NeedKind), NeedRequest{
			Kind: dec.NeedKind, EffectIndex: &idx, Question: effectQuestion(p, dec),
			Fields:       p.NeedFields,
			ActionDigest: effectDigest(h.op.ID, idx, p.Kind, p.AmountMinor),
			GuardVerdict: dec.Verdict.String(), GuardReason: dec.Reason,
			KeepLease: p.Hold, Route: dec.Route, Rule: ruleAsked(dec, p),
		}); err != nil {
			return eff, dec, err
		}
		return eff, dec, nil
	default:
		// The guard authorized the effect. Platform admission runs here, after the
		// guard but before the claim, so a Defer produces no effect row and consumes
		// no budget: the driver waits and re-proposes the same effect. A hard platform
		// deny is surfaced as a deny the driver settles on.
		retryAt, denied, err := h.admitPlatform(ctx, p)
		if err != nil {
			return storage.OperationEffect{}, EffectDecision{}, err
		}
		if !retryAt.IsZero() {
			return storage.OperationEffect{}, EffectDecision{Verdict: shadway.Allow, DeferUntil: retryAt}, nil
		}
		if denied {
			return h.denyForBudget(ctx, p, "")
		}
		eff, ok, err := h.claimGuarded(ctx, p, dec, storage.EffectAuthorized, p.AmountMinor)
		if err != nil {
			return eff, dec, err
		}
		if !ok {
			return h.denyForBudget(ctx, p, eff.GuardReason)
		}
		return eff, dec, nil
	}
}

// ruleAsked is the rule's record of a question it raised, or nil when the
// mandate, not a workspace rule, paused the effect.
func ruleAsked(dec EffectDecision, p EffectProposal) *storage.RuleDecision {
	if dec.Rule == nil {
		return nil
	}
	return &storage.RuleDecision{
		RuleID: dec.Rule.ID, Outcome: storage.RuleAsked, Summary: effectQuestion(p, dec), Remember: dec.FirstContacts,
	}
}

// claimGuarded claims one effect at the guard-assigned status, reserving spend for
// an allow or pause and none for a deny. The bool is false when a spend reservation
// could not be made, in which case the caller downgrades to a budget denial with
// the returned effect's GuardReason.
func (h *Handle) claimGuarded(ctx context.Context, p EffectProposal, dec EffectDecision, status string, amount int64) (storage.OperationEffect, bool, error) {
	claim := storage.EffectClaim{
		Kind: p.Kind, Params: p.Params, Consequence: p.Consequence,
		AmountMinor: amount, GuardVerdict: dec.Verdict.String(), GuardReason: dec.Reason,
		AuthorityVersion: dec.AuthorityVersion, Status: status,
		Event: storage.OpEventWrite{Kind: "effect.claimed", Data: effectData(p.Kind, status)},
	}
	if p.Progress != "" {
		claim.ProgressSummary = &p.Progress
	}
	op, eff, ok, err := h.store.ClaimOperationEffect(ctx, h.op.ID, h.fence(), claim)
	if err != nil {
		return storage.OperationEffect{}, false, err
	}
	if ok {
		h.op = op
	}
	return eff, ok, nil
}

// denyForBudget records a denied effect when the mandate, or the workspace's
// month, lacks the remaining spend to reserve the proposal. reason is the
// storage refusal; empty means the mandate's own authority. It reserves nothing
// and returns a deny decision, so an oversubscribed mandate fails the effect
// closed rather than dispatching it.
func (h *Handle) denyForBudget(ctx context.Context, p EffectProposal, reason string) (storage.OperationEffect, EffectDecision, error) {
	if reason == "" {
		reason = storage.SpendDeniedMandate
	}
	dec := EffectDecision{Verdict: shadway.Deny, Reason: reason}
	eff, _, err := h.claimGuarded(ctx, p, dec, storage.EffectDenied, 0)
	return eff, dec, err
}

// NeedRequest describes an ask a driver parks its operation on. An approval or
// commitment need gates a claimed effect (EffectIndex set) on a human or parent
// decision; an input need collects the Fields the driver resumes with. ExpiresAt,
// when set, is the hold's own deadline, independent of the operation deadline, so a
// lapsed hold surfaces to the parent without ending the operation. ActionDigest
// binds an approval to the exact effect it authorizes.
type NeedRequest struct {
	Kind         string
	EffectIndex  *int
	Question     string
	Fields       []byte
	ActionDigest string
	ExpiresAt    *time.Time
	GuardVerdict string
	GuardReason  string
	// KeepLease holds the lease while parked (see EffectProposal.Hold).
	KeepLease bool
	// Route and Rule are set when a workspace rule raised the need: who
	// answers it, and the rule's record of the question.
	Route *shadway.ApprovalRoute
	Rule  *storage.RuleDecision
}

// RequestApproval parks the operation on an approval need, waking the parent. The
// gated effect stays claimed with its reservation held until the answer authorizes
// or denies it.
func (h *Handle) RequestApproval(ctx context.Context, r NeedRequest) (storage.OperationNeed, error) {
	if r.Kind == "" {
		r.Kind = storage.NeedApproval
	}
	return h.openNeed(ctx, storage.OpWaitingApproval, r)
}

// RequestInput parks the operation on an input need, waking the parent for the
// Fields it must supply before the driver resumes.
func (h *Handle) RequestInput(ctx context.Context, r NeedRequest) (storage.OperationNeed, error) {
	if r.Kind == "" {
		r.Kind = storage.NeedInput
	}
	return h.openNeed(ctx, storage.OpWaitingInput, r)
}

// openNeed opens a need and parks the operation at status in one fenced write,
// releasing the lease so the runner stops driving until the need is answered.
func (h *Handle) openNeed(ctx context.Context, status string, r NeedRequest) (storage.OperationNeed, error) {
	needID := ids.New("ned")
	wakeKind := wakeKindForStatus(status)
	ev := storage.OpEventWrite{
		Kind: wakeKind, ParentWake: true,
		Data: needWakeData(h.op.ID, wakeKind, status, needID, r.Question),
	}
	op, need, err := h.store.OpenOperationNeed(ctx, h.op.ID, h.fence(), storage.OpenNeed{
		NeedID: needID, Kind: r.Kind, Status: status, EffectIndex: r.EffectIndex,
		Question: r.Question, Fields: r.Fields, ActionDigest: r.ActionDigest, ExpiresAt: r.ExpiresAt,
		ProgressSummary: r.Question, GuardVerdict: r.GuardVerdict, GuardReason: r.GuardReason,
		Event: ev, KeepLease: r.KeepLease, Route: r.Route, Rule: r.Rule,
	})
	if err != nil {
		return storage.OperationNeed{}, err
	}
	h.op = op
	return need, nil
}

// Effect decisions a held driver can observe.
const (
	DecisionApproved = "approved"
	DecisionDeclined = "declined"
	DecisionTimedOut = "timed_out"
	DecisionCanceled = "canceled"
)

// awaitPoll is how often a held driver checks for the answer. The answer is a
// person tapping a button, so a second of latency is invisible.
const awaitPoll = time.Second

// AwaitEffectDecision waits in place for the answer to a held approval (an
// effect proposed with Hold). It returns approved or declined once the need is
// answered, canceled when a cancel is requested meanwhile, or timed_out after
// wait. The lease stays held throughout, renewed by the runner's heartbeat;
// losing it cancels ctx and returns ctx's error.
func (h *Handle) AwaitEffectDecision(ctx context.Context, effectIndex int, wait time.Duration) (string, error) {
	// Waiting is wall-clock by nature: the injected clock times the ledger,
	// not how long a person takes to tap a button.
	deadline := time.Now().Add(wait)
	ticker := time.NewTicker(awaitPoll)
	defer ticker.Stop()
	for {
		eff, err := h.store.GetOperationEffect(ctx, h.op.ID, effectIndex)
		if err != nil {
			return "", err
		}
		switch eff.Status {
		case storage.EffectAuthorized:
			return DecisionApproved, h.Reload(ctx)
		case storage.EffectDenied:
			return DecisionDeclined, h.Reload(ctx)
		}
		if err := h.Reload(ctx); err != nil {
			return "", err
		}
		if h.op.CancelRequestedAt != nil {
			return DecisionCanceled, nil
		}
		if !time.Now().Before(deadline) {
			return DecisionTimedOut, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

// ReleaseHold stops waiting in place: the operation stays parked on its need,
// the lease is released, and answering the need makes it leasable again. The
// driver must free its own resources first; its drive ends here.
func (h *Handle) ReleaseHold(ctx context.Context) error {
	op, err := h.store.ReleaseOperationLease(ctx, h.op.ID, h.fence())
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// Settle drives the operation to a terminal status, records the outcome, wakes
// the parent, and releases the lease, all in one fenced write. The wake is not
// routed here. The runner's delivery sweep routes it, so settle and delivery are
// decoupled and a crash between them retries delivery on the next sweep.
func (h *Handle) Settle(ctx context.Context, status, code, summary string, outcome []byte) error {
	return h.SettleWithEvidence(ctx, status, code, summary, outcome, nil)
}

// SettleWithEvidence is Settle for an operation that can point at what proves
// its outcome, such as the Verify steps that read its writes back. The parent
// job's finish check counts a completed operation with evidence as confirmed;
// one without stays unconfirmed, the same as a sent email.
func (h *Handle) SettleWithEvidence(ctx context.Context, status, code, summary string, outcome []byte, evidence []string) error {
	kind := wakeKindForStatus(status)
	fin := h.clock.Now().UTC()
	ev := storage.OpEventWrite{
		Kind: kind, ParentWake: true,
		Data: wakeData(h.op.ID, kind, status, code, summary),
	}
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{
		Status: status, ErrorCode: &code, ProgressSummary: &summary,
		Outcome: outcome, FinishedAt: &fin, ReleaseLease: true,
		EvidenceRefs: evidence, SetEvidenceRefs: len(evidence) > 0,
		Events: []storage.OpEventWrite{ev},
	})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// ScheduleNextPoll sets when the operation should next be reconciled and releases
// the poll lease, so the runner re-leases it at that time rather than holding it
// idle between polls. An event driver's Observe calls it when the operation is
// still open and a further reconciliation may be needed.
func (h *Handle) ScheduleNextPoll(ctx context.Context, at time.Time) error {
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{
		NextPollAt: &at, SetNextPoll: true, ReleaseLease: true,
	})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// ClearNextPoll stops further reconciliation polls and releases the lease without
// settling. An event driver's Observe calls it when the provider's own webhooks
// are on time and no poll is needed, leaving the operation to advance on ingest.
func (h *Handle) ClearNextPoll(ctx context.Context) error {
	op, err := h.store.AdvanceOperation(ctx, h.op.ID, h.fence(), storage.OpAdvance{
		SetNextPoll: true, ReleaseLease: true,
	})
	if err != nil {
		return err
	}
	h.op = op
	return nil
}

// wakeData is the JSON payload a parent-wake event carries. The delivery sweep
// turns it into the task signal payload. It is secret-free by construction: only
// the operation id, kind, status, error code, and a short summary.
func wakeData(operationID, kind, status, code, summary string) []byte {
	b, _ := json.Marshal(map[string]any{
		"operation":  operationID,
		"kind":       kind,
		"status":     status,
		"error_code": code,
		"summary":    summary,
	})
	return b
}

func effectData(kind, status string) []byte {
	b, _ := json.Marshal(map[string]any{"kind": kind, "status": status})
	return b
}

// needWakeData is the payload a need's parent-wake event carries. It adds the need
// id to the standard wake shape so the parent (or a human via the parent) can
// answer the exact ask. Secret-free by construction.
func needWakeData(operationID, kind, status, needID, summary string) []byte {
	b, _ := json.Marshal(map[string]any{
		"operation": operationID,
		"kind":      kind,
		"status":    status,
		"need":      needID,
		"summary":   summary,
	})
	return b
}

// wakePayload parses a parent-wake event's data back into the signal payload the
// task receives. A malformed payload yields an empty map rather than an error, so
// one bad row never stalls the delivery sweep.
func wakePayload(data []byte) map[string]any {
	out := map[string]any{}
	if len(data) == 0 {
		return out
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// operationProof is the evidence URI for an operation wake.
func operationProof(operationID string) string {
	return fmt.Sprintf("operation://%s", operationID)
}

// RequestEffectApproval asks a person to approve one claimed effect, with
// the digest an answer must echo, and parks the operation until they answer.
// It is for a driver that decides on its own that an effect needs a person,
// outside the effect guard's rulings; fields is what the person reads.
func (h *Handle) RequestEffectApproval(ctx context.Context, eff storage.OperationEffect, question string, fields []byte) (storage.OperationNeed, error) {
	idx := eff.EffectIndex
	return h.openNeed(ctx, storage.OpWaitingApproval, NeedRequest{
		Kind: storage.NeedApproval, EffectIndex: &idx, Question: question, Fields: fields,
		ActionDigest: effectDigest(h.op.ID, idx, eff.Kind, eff.AmountMinor),
	})
}
