package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ChannelProxy is the SDK execution surface the executor wraps — *channel.Proxy
// satisfies it. The interface exists so the effect-intent machine can be tested
// against a fake channel without a live provider.
type ChannelProxy interface {
	Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error)
}

// Executor is the production capability executor. It sits between the agent loop
// and the channel proxy, and it is the boundary where an authorized decision
// becomes an authorized-and-metered effect: it admits the effect against the
// tenant's entitlement under a lock, records a durable intent before dispatch,
// runs the proxy, meters the outcome, and settles the intent.
//
// The whole Execute is one durable step (the loop wraps it). A crash re-runs it
// from the top, so every path is idempotent under the operation id: the intent
// record decides whether an effect may still be authorized, the proxy's own
// idempotency key stops a provider effect running twice, and usage is keyed by
// operation id. This is what lets a retry finalize a half-finished effect without
// ever authorizing a new one.
type Executor struct {
	proxy     ChannelProxy
	store     *storage.Store
	admission *admission.Controller
	meter     *admission.Meter
	artifacts artifactstore.Ingestor
	clock     shadway.Clock
	log       *slog.Logger
}

var _ agent.Executor = (*Executor)(nil)

// Deps are the executor's collaborators.
type Deps struct {
	Proxy ChannelProxy
	Store *storage.Store
	// Artifacts stores the objects a channel result carries. Nil means no
	// object store is configured: a result that carries artifacts then fails
	// with artifact_unavailable, and a result that carries none is unaffected.
	Artifacts artifactstore.Ingestor
	Clock     shadway.Clock
	Logger    *slog.Logger
	// Admission is the platform rate and capacity controller. Nil keeps the
	// entitlement-and-intent admission that predates the subsystem, so a deployment
	// without a policy behaves exactly as before; set, it folds the platform limits
	// into the same effect-admission transaction and can defer an over-limit effect.
	Admission *admission.Controller
	// Meter records effect-plane verdicts for observability. Nil-safe and optional,
	// so it never changes a decision.
	Meter *admission.Meter
}

// New builds the executor. Proxy, Store, Clock, and Logger are required; Admission
// is optional.
func New(d Deps) (*Executor, error) {
	if d.Proxy == nil || d.Store == nil || d.Clock == nil || d.Logger == nil {
		return nil, fmt.Errorf("execution: Proxy, Store, Clock, and Logger are required")
	}
	return &Executor{
		proxy: d.Proxy, store: d.Store, admission: d.Admission, meter: d.Meter,
		artifacts: d.Artifacts, clock: d.Clock, log: d.Logger,
	}, nil
}

// Execute runs one authorized action through the effect-intent machine.
//
// Scope is derived server-side from the operation id, never trusted from the
// request: the id names the task, the task names the tenant and mandate, and the
// grant's credential ref must match that scope or the call fails as a wiring bug.
// A ref that names another tenant is never authority on its own.
func (e *Executor) Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	opID := req.IdempotencyKey
	taskID, err := taskIDFromOperationID(opID)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	tm, err := e.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("execution: derive scope for %s: %w", opID, err)
	}

	resourceID, err := e.validateRef(req.CredentialRef, tm)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}

	intent, deferUntil, leaseHolder, err := e.admitEffect(ctx, opID, req, tm, taskID, resourceID)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	if !deferUntil.IsZero() {
		// Platform admission deferred the effect: no intent, no charge. Report the
		// durable-wait signal so the loop parks and re-admits the same operation id.
		return channel.ExecuteOutcome{DeferUntil: deferUntil}, nil
	}
	switch intent.State {
	case storage.IntentAbandoned:
		// A refused effect never dispatches: it replays its recorded denial code
		// as the action's result, deterministic across every retry.
		return recordedFailure(intent.ErrorCode), nil
	case storage.IntentResolved:
		// Already settled. Replay the provider's outcome for the caller (the proxy
		// adopts the recorded effect, running nothing new) without re-metering or
		// re-marking — the terminal state stands.
		return e.proxy.Execute(ctx, req)
	default:
		// claimed or executed: an authorized effect, not yet settled. Dispatch
		// (or resume) and finalize — every step idempotent under the operation id.
		return e.dispatchAndFinalize(ctx, req, tm, opID, leaseHolder)
	}
}

// validateRef checks the grant's credential ref against the server-derived scope
// and returns the resource id it names. An empty ref is allowed (the action needs
// no managed resource); a ref whose tenant or mandate does not match the derived
// scope is a wiring bug, surfaced as a hard error rather than a recorded result.
func (e *Executor) validateRef(ref string, tm storage.TaskMandate) (string, error) {
	if ref == "" {
		return "", nil
	}
	cr, err := parseCredentialRef(ref)
	if err != nil {
		return "", err
	}
	if cr.OrgID != tm.OrgID || cr.Mode != tm.Mode || cr.MandateID != tm.MandateID {
		return "", fmt.Errorf("execution: credential ref scope %s/%s/%s does not match derived scope %s/%s/%s",
			cr.OrgID, cr.Mode, cr.MandateID, tm.OrgID, tm.Mode, tm.MandateID)
	}
	return cr.ResourceID, nil
}

// admitEffect returns the effect intent governing this operation, admitting a
// fresh one when none exists. An existing intent is returned as-is: its decision
// was made once and is never re-authorized, so a resumed claimed/executed/resolved
// effect skips admission and a replayed abandonment stays abandoned.
//
// The second return is a non-zero retry time when platform admission deferred the
// effect: no intent was written and nothing was charged, and the caller reports the
// durable-wait signal rather than dispatching. Entitlement admission alone (no
// controller wired) never defers, so that path always returns a zero time.
//
// The third return is the holder of a request-class capacity lease this admission
// took, or empty. The caller releases it the moment transport returns, so the slot
// is not held through the settle bookkeeping. It is empty on a replay (the original
// run released it) and when no capacity rule applied.
func (e *Executor) admitEffect(ctx context.Context, opID string, req channel.ExecuteRequest, tm storage.TaskMandate, taskID, resourceID string) (storage.EffectIntent, time.Time, string, error) {
	intent, err := e.store.GetEffectIntent(ctx, opID)
	if err == nil {
		return intent, time.Time{}, "", nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return storage.EffectIntent{}, time.Time{}, "", err
	}

	action := req.Action.Name
	family := actionFamily(action)
	addon, _ := entitlements.AddonFor(action)
	needsResource := addon.ExecutionResourceType != ""

	admitReq := storage.AdmitRequest{
		OperationID: opID, OrgID: tm.OrgID, Mode: tm.Mode, TaskID: taskID,
		Capability: action, Action: action, Addon: family, WorkflowID: taskID,
		WindowStart: entitlements.QuotaWindowStart(e.clock.Now()), Now: e.clock.Now(),
	}
	decide := func(snap storage.EntitlementSnapshot) storage.AdmitDecision {
		// A capability that runs against a managed resource but has no active one
		// pinned cannot execute: refuse before the entitlement even matters, and
		// record the denial so its replay is deterministic.
		if needsResource && resourceID == "" {
			return storage.AdmitDecision{Admit: false, ErrorCode: entitlements.CodeUnavailable}
		}
		return entitlements.Admit(snap)
	}
	emit := startedEventFactory(tm.MandateID, action)

	if e.admission == nil {
		intent, err := e.store.AdmitEffectIntent(ctx, admitReq, decide, emit)
		return intent, time.Time{}, "", err
	}
	return e.admitEffectWithPolicy(ctx, admitReq, req, tm, decide, emit)
}

// admitEffectWithPolicy runs the widened admission that folds the platform rate and
// capacity limits into the effect-intent transaction. It resolves the effective
// policy into a plan, binds it atomically, and refreshes and retries exactly once
// if the transaction found the cached plan's epoch stale, so an urgent limit
// change binds immediately.
func (e *Executor) admitEffectWithPolicy(ctx context.Context, admitReq storage.AdmitRequest, req channel.ExecuteRequest, tm storage.TaskMandate, decide func(storage.EntitlementSnapshot) storage.AdmitDecision, emit storage.IntentEventFactory) (storage.EffectIntent, time.Time, string, error) {
	adReq := admission.Request{
		OrgID: tm.OrgID, Mode: tm.Mode, Plane: admission.PlaneEffect,
		Resource: actionFamily(req.Action.Name), Scopes: effectScopes(tm),
		OperationID: admitReq.OperationID, Now: admitReq.Now,
	}
	// An inline effect holds its slot only across the transport call, so it takes a
	// request-class lease; the TTL is just the reaper backstop for a crash between
	// admit and release.
	plan, err := e.admission.PlanEffect(ctx, adReq, admission.LeaseRequest, effectLeaseTTL)
	if err != nil {
		return storage.EffectIntent{}, time.Time{}, "", fmt.Errorf("execution: plan effect admission %s: %w", admitReq.OperationID, err)
	}
	adm, err := e.store.AdmitEffect(ctx, admitReq, plan, decide, emit)
	if errors.Is(err, storage.ErrStalePolicy) {
		e.admission.Invalidate(tm.OrgID, tm.Mode)
		if plan, err = e.admission.PlanEffect(ctx, adReq, admission.LeaseRequest, effectLeaseTTL); err != nil {
			return storage.EffectIntent{}, time.Time{}, "", fmt.Errorf("execution: replan effect admission %s: %w", admitReq.OperationID, err)
		}
		adm, err = e.store.AdmitEffect(ctx, admitReq, plan, decide, emit)
	}
	if err != nil {
		return storage.EffectIntent{}, time.Time{}, "", err
	}
	// Record the fresh verdict once, here on the decision path: a replayed effect
	// returns from admitEffect before reaching this function, so a retry never
	// double-counts.
	e.meter.Verdict(admission.PlaneEffect, adm.Verdict)
	if adm.Verdict == admission.VerdictDefer {
		return storage.EffectIntent{}, adm.RetryAt, "", nil
	}
	// A request-class lease this admission took is released the moment transport
	// returns, so name its holder for the caller. Only a plan with a capacity rule
	// takes one.
	var leaseHolder string
	if planHoldsCapacity(plan) {
		leaseHolder = admitReq.OperationID
	}
	return adm.Intent, time.Time{}, leaseHolder, nil
}

// planHoldsCapacity reports whether the plan acquires a capacity lease on an Allow,
// so the caller knows there is a slot to release after transport.
func planHoldsCapacity(plan admission.EffectPlan) bool {
	for _, es := range plan.Scopes {
		if es.Capacity != nil {
			return true
		}
	}
	return false
}

// effectLeaseTTL backstops a request-class capacity lease if the executor crashes
// between admission and releasing the slot after transport. The reaper reclaims it
// then, so it is a coarse ceiling on a stuck transport, not a tuned value.
const effectLeaseTTL = 15 * time.Minute

// effectScopes are the platform-limit dimensions an inline effect is admitted
// against: the org, and the provider account its capability draws from. A policy
// with no rule for a scope leaves it uncapped, so naming a scope here never imposes
// a limit on its own.
func effectScopes(tm storage.TaskMandate) []admission.Scope {
	return []admission.Scope{
		{Kind: admission.ScopeOrg, ID: tm.OrgID},
	}
}

// dispatchAndFinalize runs the proxy and settles the intent. It is the shared tail
// for a freshly admitted effect and for every resumed one, because each step is
// idempotent under the operation id: re-dispatch replays the provider outcome
// without a second external effect, usage is recorded once, and the marks are
// plain state sets. A transport error leaves the intent claimed/executed for the
// durable step to retry.
func (e *Executor) dispatchAndFinalize(ctx context.Context, req channel.ExecuteRequest, tm storage.TaskMandate, opID, leaseHolder string) (channel.ExecuteOutcome, error) {
	resolved := resolvedEventFactory(tm.MandateID, req.Action.Name)
	dispatchedAt, err := e.store.RecordEffectDispatchTime(ctx, opID, e.clock.Now())
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	outcome, err := e.proxy.Execute(ctx, req)
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	// The provider call has returned, so release the request-class concurrency slot
	// now rather than holding it through the metering and settle that follow: a
	// bookkeeping tail (a failed RecordUsage leaving the intent executed) must not
	// pin a provider slot. The reaper backstops this if the release itself is lost.
	if leaseHolder != "" {
		if err := e.store.ReleaseHolderLeases(ctx, leaseHolder, admission.LeaseRequest); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}
	if _, err := e.store.MarkEffectIntentExecuted(ctx, opID); err != nil {
		return channel.ExecuteOutcome{}, err
	}

	res := outcome.Result
	// An indeterminate outcome is the one terminal-less state: the effect may or
	// may not have landed, so the intent stays executed and a later retry re-runs
	// the proxy — which adopts the in-flight attempt and resolves it under the
	// same operation id.
	if res.Indeterminate {
		return outcome, nil
	}
	consumption := serviceConsumption(req.Action.Name, res)
	// Fetched objects are stored here, inside the same durable step as the
	// dispatch, and replaced by handles before the result leaves this package.
	// A storage failure converts the result to a failed one with a stable code:
	// the provider's effect stands, and the model learns the bytes are gone.
	if len(res.Artifacts) != 0 {
		res = e.storeArtifacts(ctx, res, tm, opID)
		outcome.Result = res
	}
	// Provider consumption can occur even when the business action fails.
	if res.CostNanoUSD != nil || consumption != nil {
		cost := storage.ProviderCost{OperationID: opID, OrgID: tm.OrgID, Mode: tm.Mode,
			Provider: actionFamily(req.Action.Name), Kind: req.Action.Name,
			Currency: "USD", OccurredAt: dispatchedAt, Unknown: res.CostNanoUSD == nil}
		if res.CostNanoUSD != nil {
			if *res.CostNanoUSD < 0 {
				return channel.ExecuteOutcome{}, errors.New("execution: negative provider cost requires reconciliation")
			}
			cost.AmountMicros = *res.CostNanoUSD / 1000
			cost.AmountDecimal = big.NewRat(*res.CostNanoUSD, 1_000_000_000).FloatString(9)
		}
		if err := e.store.RecordProviderCost(ctx, cost); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}
	if consumption != nil {
		consumption.MeasurementID = opID + ":" + consumption.Meter
		consumption.OperationID = opID
		consumption.OrgID = tm.OrgID
		consumption.Mode = tm.Mode
		consumption.MandateID = tm.MandateID
		consumption.Capability = req.Action.Name
		consumption.At = dispatchedAt
		if err := e.store.RecordUsage(ctx, *consumption); err != nil {
			return channel.ExecuteOutcome{}, err
		}
	}
	if res.OK {
		if err := e.store.RecordUsage(ctx, storage.UsageRecord{
			OperationID: opID, OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID,
			Capability: req.Action.Name, ActionClass: string(req.Action.Effect), Units: 1, At: dispatchedAt,
		}); err != nil {
			// Leave the intent executed: the retry re-enters this path and
			// finalizes, regardless of the entitlement's state by then.
			return channel.ExecuteOutcome{}, err
		}
		if _, err := e.store.MarkEffectIntentResolved(ctx, opID, "", resolved); err != nil {
			return channel.ExecuteOutcome{}, err
		}
		return outcome, nil
	}
	// A definitive provider failure is terminal: resolve it with its code so the
	// intent is never left executed forever. Failed outcomes do not increment
	// the legacy action-count quota; measured provider consumption above remains.
	if _, err := e.store.MarkEffectIntentResolved(ctx, opID, res.Err, resolved); err != nil {
		return channel.ExecuteOutcome{}, err
	}
	return outcome, nil
}

// recordedFailure is the result a refused effect replays: a failed result
// carrying the recorded denial code, and no dispatch.
func recordedFailure(code string) channel.ExecuteOutcome {
	return channel.ExecuteOutcome{Result: shadway.Result{OK: false, Err: code}}
}

// taskIDFromOperationID recovers the task id from an execution operation id. A
// loop action keys as exec:<task>:<wake>:<idx>, and a live in-call invocation as
// exec:<task>:inv:<invocation_id>. Both carry the task id followed by two trailing
// coordinates, so stripping the two rightmost colon segments recovers the task id
// intact; ids never contain a colon.
//
// The inv: form is called out explicitly rather than left to the generic strip so
// the invocation key path is legible and a future task-id or coordinate scheme
// cannot silently mis-parse it into a different task's scope.
func taskIDFromOperationID(opID string) (string, error) {
	rest, ok := strings.CutPrefix(opID, "exec:")
	if !ok {
		return "", fmt.Errorf("execution: operation id %q is not an execution key", opID)
	}
	if inv := strings.LastIndex(rest, ":inv:"); inv > 0 {
		return rest[:inv], nil
	}
	idx := strings.LastIndexByte(rest, ':')
	if idx <= 0 {
		return "", fmt.Errorf("execution: operation id %q is missing its coordinates", opID)
	}
	wake := strings.LastIndexByte(rest[:idx], ':')
	if wake <= 0 {
		return "", fmt.Errorf("execution: operation id %q is missing its wake coordinate", opID)
	}
	return rest[:wake], nil
}

// actionFamily is the add-on family of a dotted action name — the segment before
// the first dot, matching how usage and intents group a namespace's quota.
func actionFamily(action string) string {
	if i := strings.IndexByte(action, '.'); i > 0 {
		return action[:i]
	}
	return action
}
