package storage

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrStalePolicy is returned by AdmitEffect when the plan was compiled from a
// policy epoch that is no longer current. The caller refreshes its cached policy
// and retries admission once, so an urgent limit change binds inside the
// transaction rather than only after the resolver cache expires.
var ErrStalePolicy = errors.New("storage: admission policy epoch is stale")

var ErrAdmissionLeaseLost = errors.New("storage: admission lease no longer exists")

// EffectAdmission is the outcome of the widened effect-admission transaction. The
// verdict decides which of the other fields carry meaning: Allow and Deny record
// an intent (a claimed one, or an abandoned one holding the denial code); Defer
// records nothing durable but names when to retry and which rule and scope parked
// the operation.
type EffectAdmission struct {
	Verdict  admission.Verdict
	Intent   EffectIntent
	RetryAt  time.Time
	Code     string
	Rule     string
	Scope    admission.Scope
	PolicyID string
}

// AdmitEffect is the one authoritative decision for a provider-affecting effect,
// made atomically in a single transaction. It extends the entitlement-and-intent
// admission with the platform's rate and capacity limits: it is never split, so a
// decision and its charge commit together or not at all.
//
// The transaction, in canonical lock order:
//
//   - replay: a decided operation returns its recorded verdict unchanged.
//   - epoch check: a plan from a superseded policy is refused with ErrStalePolicy.
//   - rate rows (sorted), then the entitlement row, are locked and evaluated
//     purely: nothing is charged while the verdict is still forming.
//   - a hard Deny (entitlement exhausted, or a rule set to zero) always wins over a
//     transient Defer, so a run never parks on a limit a ceiling would refuse
//     anyway. Deny records an abandoned intent and charges nothing.
//   - a rate window that is spent Defers: the transaction rolls back so nothing is
//     charged, and the wait is parked separately for the waiter registry.
//   - only when rate and entitlement both admit is capacity acquired (the strict
//     semaphore, which mutates), and only on a full Allow does anything commit:
//     the advanced rate arrivals, the capacity leases, the reservations, the
//     claimed intent, and its start event.
//
// decide is the pure entitlement predicate, the same one the plain admission runs;
// plan carries the resolved platform rules. A plan with no scopes reduces this to
// exactly the entitlement-and-intent decision that predates the subsystem.
func (s *Store) AdmitEffect(ctx context.Context, req AdmitRequest, plan admission.EffectPlan, decide func(EntitlementSnapshot) AdmitDecision, emit IntentEventFactory) (EffectAdmission, error) {
	const cost = 1
	out := EffectAdmission{PolicyID: plan.PolicyID}
	// errDefer forces the transaction to roll back so a Defer charges nothing, while
	// out already carries the retry metadata. It never escapes this method.
	errDefer := errors.New("admission: defer, rolling back speculative charges")

	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if existing, err := q.GetEffectIntent(ctx, req.OperationID); err == nil {
			out.Verdict, out.Intent, out.Code = verdictForIntent(existing), effectIntentFromRow(existing), existing.ErrorCode
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read intent %s: %w", req.OperationID, err)
		}

		if err := verifyEffectEpoch(ctx, q, req.OrgID, req.Mode, plan); err != nil {
			return err
		}

		scopes := sortEffectScopes(plan.Scopes)

		// Pure evaluation of rate and any allow-none capacity: locks are taken but no
		// row is mutated, so the verdict can resolve before anything is charged.
		var (
			denyCode, denyRule string
			denyScope          admission.Scope
			deferRule          string
			deferScope         admission.Scope
			deferRetry         time.Time
			tats               []rateWrite
		)
		captureDeny := func(code, rule string, scope admission.Scope) {
			if denyCode == "" {
				denyCode, denyRule, denyScope = code, rule, scope
			}
		}
		for _, es := range scopes {
			if es.Capacity != nil && es.Capacity.Max == 0 {
				captureDeny(admission.CodeCapacityLimited, es.RuleID, es.Scope)
			}
			if es.Rate == nil {
				continue
			}
			if es.Rate.Rate == 0 {
				captureDeny(admission.CodeRateLimited, es.RuleID, es.Scope)
				continue
			}
			tat, err := lockRateTat(ctx, q, es.RuleID, es.Scope)
			if err != nil {
				return err
			}
			res := admission.EvaluateRate(*es.Rate, cost, req.Now, tat)
			if !res.Admitted {
				if res.RetryAt.After(deferRetry) {
					deferRetry, deferRule, deferScope = res.RetryAt, es.RuleID, es.Scope
				}
				continue
			}
			tats = append(tats, rateWrite{ruleID: es.RuleID, scope: es.Scope, tat: res.NewTAT})
		}

		snap, err := admissionSnapshot(ctx, q, req)
		if err != nil {
			return err
		}
		entDecision := decide(snap)

		// Deny wins over Defer. Entitlement is the more fundamental ceiling, so its
		// code stands when both the entitlement and a zero rule refuse.
		if !entDecision.Admit {
			denyCode, denyRule, denyScope = entDecision.ErrorCode, "", admission.Scope{}
		}
		if denyCode != "" {
			intent, err := insertDecidedIntent(ctx, q, req, IntentAbandoned, denyCode, emit)
			if err != nil {
				return err
			}
			out.Verdict, out.Intent, out.Code, out.Rule, out.Scope = admission.VerdictDeny, intent, denyCode, denyRule, denyScope
			return nil
		}
		if !deferRetry.IsZero() {
			out.Verdict, out.Code, out.RetryAt, out.Rule, out.Scope =
				admission.VerdictDefer, admission.CodeRateLimited, deferRetry, deferRule, deferScope
			return errDefer
		}

		// Rate and entitlement admit. Acquire capacity last, because it mutates.
		for _, es := range scopes {
			if es.Capacity == nil {
				continue
			}
			_, admitted, err := acquireLeaseTx(ctx, q, es.RuleID, es.Scope, req.OperationID,
				plan.Class, int(es.Capacity.Max), req.Now.Add(plan.LeaseTTL))
			if err != nil {
				return err
			}
			if !admitted {
				out.Verdict, out.Code, out.RetryAt, out.Rule, out.Scope =
					admission.VerdictDefer, admission.CodeCapacityLimited,
					admission.CapacityDeferRetry(req.Now), es.RuleID, es.Scope
				return errDefer
			}
		}

		for _, w := range tats {
			if err := writeRateTat(ctx, q, w.ruleID, w.scope, w.tat); err != nil {
				return err
			}
		}
		for _, es := range scopes {
			if _, err := q.InsertReservation(ctx, sqlcgen.InsertReservationParams{
				OperationID: req.OperationID, RuleID: es.RuleID,
				ScopeKind: es.Scope.Kind.String(), ScopeID: es.Scope.ID, Units: cost,
			}); err != nil {
				return fmt.Errorf("reserve %s/%s: %w", req.OperationID, es.RuleID, err)
			}
		}
		intent, err := insertDecidedIntent(ctx, q, req, IntentClaimed, "", emit)
		if err != nil {
			return err
		}
		out.Verdict, out.Intent = admission.VerdictAllow, intent
		return nil
	})
	if errors.Is(err, errDefer) {
		// The decision rolled back, charging nothing. Park the wait in its own
		// transaction so the waiter registry can wake or time out the operation.
		if perr := s.parkEffectWait(ctx, req, plan, out); perr != nil {
			return EffectAdmission{}, perr
		}
		return out, nil
	}
	if errors.Is(err, ErrStalePolicy) {
		return EffectAdmission{}, ErrStalePolicy
	}
	if err != nil {
		return EffectAdmission{}, fmt.Errorf("storage: admit effect %s: %w", req.OperationID, err)
	}
	return out, nil
}

// rateWrite is a rate arrival to persist on Allow, collected during the pure
// evaluation so the advance is applied only once the whole decision commits.
type rateWrite struct {
	ruleID string
	scope  admission.Scope
	tat    time.Time
}

// insertDecidedIntent records the intent an admission resolved to and emits its
// start-or-denial event in the same transaction. A concurrent admission of the same
// operation id that won the insert has its decision stand: the survivor is returned
// and nothing is re-announced.
func insertDecidedIntent(ctx context.Context, q *sqlcgen.Queries, req AdmitRequest, state, code string, emit IntentEventFactory) (EffectIntent, error) {
	inserted, err := q.InsertEffectIntent(ctx, sqlcgen.InsertEffectIntentParams{
		OperationID: req.OperationID, OrgID: req.OrgID, Mode: req.Mode,
		TaskID: strPtr(req.TaskID), Capability: req.Capability, Action: req.Action,
		State: state, ErrorCode: code,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		survivor, err := q.GetEffectIntent(ctx, req.OperationID)
		if err != nil {
			return EffectIntent{}, fmt.Errorf("read raced intent %s: %w", req.OperationID, err)
		}
		return effectIntentFromRow(survivor), nil
	}
	if err != nil {
		return EffectIntent{}, fmt.Errorf("insert intent %s: %w", req.OperationID, err)
	}
	if err := emitIntentEvent(ctx, q, effectIntentFromRow(inserted), emit); err != nil {
		return EffectIntent{}, err
	}
	return effectIntentFromRow(inserted), nil
}

// parkEffectWait records the deferred operation in the waiter registry, in its own
// transaction after the decision rolled back. The wait charges nothing; it only
// lets a freed resource or the timeout fallback re-admit the same operation.
func (s *Store) parkEffectWait(ctx context.Context, req AdmitRequest, plan admission.EffectPlan, out EffectAdmission) error {
	return s.ParkWait(ctx, admission.Wait{
		OperationID: req.OperationID, WorkflowID: req.WorkflowID, OrgID: req.OrgID, Mode: req.Mode,
		Rule: out.Rule, Scope: out.Scope, Resource: plan.Resource, RetryAt: out.RetryAt,
	})
}

// OperationEffectAdmitRequest is one effect inside a long-lived operation seeking
// platform admission. The operation and the next effect index together identify the
// charge, so a re-drive that re-proposes the same not-yet-claimed effect re-admits
// under the same holder (idempotent), while a claimed effect's successor is a fresh
// one. WorkflowID is the operation to wake when a deferred effect is later resumed.
type OperationEffectAdmitRequest struct {
	OperationID string
	EffectIndex int64
	OrgID       string
	Mode        string
	WorkflowID  string
	Now         time.Time
}

// AdmitOperationEffect is the platform's rate and capacity decision for an effect
// taken inside a long-lived operation (a commitment during a live call, an act in a
// browser session). It is the second effect-admission integration point: the
// executor admits inline effects, this admits operation-internal ones, so neither
// bypasses the platform limits.
//
// It charges nothing on a Defer or Deny, and on an Allow it charges the rate
// arrivals, acquires the capacity leases, and records the reservations, all in one
// transaction. It does not touch the operation's own budget or effect rows: the
// caller runs this before it claims, so a Defer never produces an operation effect
// and never consumes step or spend budget. Entitlement is the parent task's concern
// and is not re-checked here.
//
// A replay whose holder already reserved returns Allow without re-charging, so a
// re-drive of an admitted-but-unclaimed effect does not double count.
func (s *Store) AdmitOperationEffect(ctx context.Context, req OperationEffectAdmitRequest, plan admission.EffectPlan) (EffectAdmission, error) {
	const cost = 1
	holder := fmt.Sprintf("opeff:%s:%d", req.OperationID, req.EffectIndex)
	out := EffectAdmission{PolicyID: plan.PolicyID}
	errDefer := errors.New("admission: defer, rolling back speculative charges")

	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if charged, err := q.CountReservationsForOperation(ctx, holder); err != nil {
			return fmt.Errorf("count reservations %s: %w", holder, err)
		} else if charged > 0 {
			out.Verdict = admission.VerdictAllow
			return nil
		}
		if err := verifyEffectEpoch(ctx, q, req.OrgID, req.Mode, plan); err != nil {
			return err
		}

		scopes := sortEffectScopes(plan.Scopes)
		var (
			denyCode, denyRule string
			denyScope          admission.Scope
			deferRule          string
			deferScope         admission.Scope
			deferRetry         time.Time
			tats               []rateWrite
		)
		captureDeny := func(code, rule string, scope admission.Scope) {
			if denyCode == "" {
				denyCode, denyRule, denyScope = code, rule, scope
			}
		}
		for _, es := range scopes {
			if es.Capacity != nil && es.Capacity.Max == 0 {
				captureDeny(admission.CodeCapacityLimited, es.RuleID, es.Scope)
			}
			if es.Rate == nil {
				continue
			}
			if es.Rate.Rate == 0 {
				captureDeny(admission.CodeRateLimited, es.RuleID, es.Scope)
				continue
			}
			tat, err := lockRateTat(ctx, q, es.RuleID, es.Scope)
			if err != nil {
				return err
			}
			res := admission.EvaluateRate(*es.Rate, cost, req.Now, tat)
			if !res.Admitted {
				if res.RetryAt.After(deferRetry) {
					deferRetry, deferRule, deferScope = res.RetryAt, es.RuleID, es.Scope
				}
				continue
			}
			tats = append(tats, rateWrite{ruleID: es.RuleID, scope: es.Scope, tat: res.NewTAT})
		}

		if denyCode != "" {
			out.Verdict, out.Code, out.Rule, out.Scope = admission.VerdictDeny, denyCode, denyRule, denyScope
			return nil
		}
		if !deferRetry.IsZero() {
			out.Verdict, out.Code, out.RetryAt, out.Rule, out.Scope =
				admission.VerdictDefer, admission.CodeRateLimited, deferRetry, deferRule, deferScope
			return errDefer
		}

		for _, es := range scopes {
			if es.Capacity == nil {
				continue
			}
			_, admitted, err := acquireLeaseTx(ctx, q, es.RuleID, es.Scope, holder,
				plan.Class, int(es.Capacity.Max), req.Now.Add(plan.LeaseTTL))
			if err != nil {
				return err
			}
			if !admitted {
				out.Verdict, out.Code, out.RetryAt, out.Rule, out.Scope =
					admission.VerdictDefer, admission.CodeCapacityLimited,
					admission.CapacityDeferRetry(req.Now), es.RuleID, es.Scope
				return errDefer
			}
		}

		for _, w := range tats {
			if err := writeRateTat(ctx, q, w.ruleID, w.scope, w.tat); err != nil {
				return err
			}
		}
		for _, es := range scopes {
			if _, err := q.InsertReservation(ctx, sqlcgen.InsertReservationParams{
				OperationID: holder, RuleID: es.RuleID,
				ScopeKind: es.Scope.Kind.String(), ScopeID: es.Scope.ID, Units: cost,
			}); err != nil {
				return fmt.Errorf("reserve %s/%s: %w", holder, es.RuleID, err)
			}
		}
		out.Verdict = admission.VerdictAllow
		return nil
	})
	if errors.Is(err, errDefer) {
		if perr := s.ParkWait(ctx, admission.Wait{
			OperationID: holder, WorkflowID: req.WorkflowID, OrgID: req.OrgID, Mode: req.Mode,
			Rule: out.Rule, Scope: out.Scope, Resource: plan.Resource, RetryAt: out.RetryAt,
		}); perr != nil {
			return EffectAdmission{}, perr
		}
		return out, nil
	}
	if errors.Is(err, ErrStalePolicy) {
		return EffectAdmission{}, ErrStalePolicy
	}
	if err != nil {
		return EffectAdmission{}, fmt.Errorf("storage: admit operation effect %s: %w", holder, err)
	}
	return out, nil
}

// verifyEffectEpoch refuses a plan compiled from a superseded policy. With no
// configured policy the platform default is authoritative, so a plan from it
// (epoch 0) is current and any other is stale.
func verifyEffectEpoch(ctx context.Context, q *sqlcgen.Queries, orgID, mode string, plan admission.EffectPlan) error {
	row, err := q.GetCurrentPolicyEpoch(ctx, sqlcgen.GetCurrentPolicyEpochParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		if plan.Epoch != 0 {
			return ErrStalePolicy
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read current policy epoch %s/%s: %w", orgID, mode, err)
	}
	if row.Epoch != plan.Epoch {
		return ErrStalePolicy
	}
	return nil
}

// verdictForIntent maps a replayed intent's state to the verdict that produced it:
// an abandoned intent recorded a Deny, every live state recorded an Allow.
func verdictForIntent(row sqlcgen.EffectIntent) admission.Verdict {
	if row.State == IntentAbandoned {
		return admission.VerdictDeny
	}
	return admission.VerdictAllow
}

// sortEffectScopes orders the plan's scopes so every admission locks its rows in
// one canonical order, which is what keeps concurrent multi-rule admissions from
// deadlocking. The order is by rule, then scope kind, then scope id.
func sortEffectScopes(scopes []admission.EffectScope) []admission.EffectScope {
	out := make([]admission.EffectScope, len(scopes))
	copy(out, scopes)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.RuleID != b.RuleID {
			return a.RuleID < b.RuleID
		}
		if a.Scope.Kind != b.Scope.Kind {
			return a.Scope.Kind < b.Scope.Kind
		}
		return a.Scope.ID < b.Scope.ID
	})
	return out
}

// This file is the Postgres mechanism behind admission control: the rate-state,
// strict-semaphore, reservation, and wait rows. It is only the mechanism. No
// policy is interpreted here and nothing is enforced yet; the controller that
// turns these into Allow / Deny / Defer verdicts, and the effect-transaction that
// shares AdmitEffectIntent's lock, come in later phases. The methods exist so
// those phases have a tested substrate to build on.

// AdmitRate runs one GCRA rate decision against the (rule, scope) row. It locks
// the row, evaluates the arrival with the pure algorithm, and on a conforming
// arrival stores the advanced arrival time back, all in one transaction. A
// deferred arrival writes nothing, so it reserves no tokens. A missing row is an
// empty bucket.
func (s *Store) AdmitRate(ctx context.Context, ruleID string, scope admission.Scope, rate admission.CompiledRate, cost int64, now time.Time) (admission.RateOutcome, error) {
	var out admission.RateOutcome
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		tat, err := lockRateTat(ctx, q, ruleID, scope)
		if err != nil {
			return err
		}
		out = admission.EvaluateRate(rate, cost, now, tat)
		if !out.Admitted {
			return nil
		}
		return writeRateTat(ctx, q, ruleID, scope, out.NewTAT)
	})
	if err != nil {
		return admission.RateOutcome{}, fmt.Errorf("storage: admit rate %s/%s: %w", ruleID, scope, err)
	}
	return out, nil
}

// lockRateTat locks the (rule, scope) rate row FOR UPDATE and returns its stored
// arrival time, or the zero time when no row exists, which the GCRA algorithm reads
// as an empty bucket. The lock is held for the rest of the caller's transaction, so
// a widened effect admission can lock several rate rows and only then decide.
func lockRateTat(ctx context.Context, q *sqlcgen.Queries, ruleID string, scope admission.Scope) (time.Time, error) {
	tat, err := q.LockRateState(ctx, sqlcgen.LockRateStateParams{
		RuleID: ruleID, ScopeKind: scope.Kind.String(), ScopeID: scope.ID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, fmt.Errorf("lock rate state %s/%s: %w", ruleID, scope, err)
	}
	return tat, nil
}

// writeRateTat stores the advanced arrival time after a conforming arrival. It runs
// only on an Allow, so a Deny or Defer that never calls it charges the rate nothing.
func writeRateTat(ctx context.Context, q *sqlcgen.Queries, ruleID string, scope admission.Scope, tat time.Time) error {
	if err := q.UpsertRateState(ctx, sqlcgen.UpsertRateStateParams{
		RuleID: ruleID, ScopeKind: scope.Kind.String(), ScopeID: scope.ID, Tat: tat,
	}); err != nil {
		return fmt.Errorf("store rate state %s/%s: %w", ruleID, scope, err)
	}
	return nil
}

// AcquireLease takes one strict-semaphore slot for holder against the (rule,
// scope) pool. It is idempotent: a holder that already owns a slot gets its
// existing lease back without a second charge, so a replay never double-counts.
// admitted is false when the pool is at capacity, which is the caller's Defer
// signal; cap is the effective maximum from the policy and must be at least one,
// since a cap of zero is turned into a Deny before capacity is ever consulted.
func (s *Store) AcquireLease(ctx context.Context, ruleID string, scope admission.Scope, holder string, class admission.LeaseClass, capacity int, expiresAt time.Time) (lease admission.Lease, admitted bool, err error) {
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		lease, admitted, err = acquireLeaseTx(ctx, q, ruleID, scope, holder, class, capacity, expiresAt)
		return err
	})
	if err != nil {
		return admission.Lease{}, false, fmt.Errorf("storage: acquire lease %s/%s: %w", ruleID, scope, err)
	}
	return lease, admitted, nil
}

// acquireLeaseTx takes one strict-semaphore slot on the caller's transaction. It
// is the shared mechanism behind both the standalone AcquireLease and the widened
// effect admission, so the semaphore has exactly one implementation. admitted is
// false when the pool is at capacity, the caller's Defer signal. A holder that
// already owns a slot gets its lease back without a second charge, so a replay
// never double-counts.
func acquireLeaseTx(ctx context.Context, q *sqlcgen.Queries, ruleID string, scope admission.Scope, holder string, class admission.LeaseClass, capacity int, expiresAt time.Time) (admission.Lease, bool, error) {
	kind, id := scope.Kind.String(), scope.ID

	existing, err := q.GetLeaseByHolder(ctx, sqlcgen.GetLeaseByHolderParams{
		RuleID: ruleID, ScopeKind: kind, ScopeID: id, Holder: holder,
	})
	if err == nil {
		return leaseFromRow(existing), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return admission.Lease{}, false, fmt.Errorf("read lease: %w", err)
	}

	if _, err := q.AcquireCapacity(ctx, sqlcgen.AcquireCapacityParams{
		RuleID: ruleID, ScopeKind: kind, ScopeID: id, Cap: int32(capacity),
	}); errors.Is(err, pgx.ErrNoRows) {
		// The conditional update matched nothing: the pool is full. Leave the verdict
		// to the caller as a Defer.
		return admission.Lease{}, false, nil
	} else if err != nil {
		return admission.Lease{}, false, fmt.Errorf("acquire capacity: %w", err)
	}

	row, err := q.InsertLease(ctx, sqlcgen.InsertLeaseParams{
		LeaseID: ids.New("lease"), RuleID: ruleID, ScopeKind: kind, ScopeID: id,
		Holder: holder, Class: class.String(), ExpiresAt: expiresAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// A concurrent acquire for the same holder won the insert. That is the same
		// holder, so our increment is a double count: undo it and return the survivor.
		// In practice a single operation's steps are serialized, so this is a
		// defensive path, not a hot one.
		if err := q.ReleaseCapacity(ctx, sqlcgen.ReleaseCapacityParams{
			RuleID: ruleID, ScopeKind: kind, ScopeID: id,
		}); err != nil {
			return admission.Lease{}, false, fmt.Errorf("undo raced capacity: %w", err)
		}
		survivor, err := q.GetLeaseByHolder(ctx, sqlcgen.GetLeaseByHolderParams{
			RuleID: ruleID, ScopeKind: kind, ScopeID: id, Holder: holder,
		})
		if err != nil {
			return admission.Lease{}, false, fmt.Errorf("read raced lease: %w", err)
		}
		return leaseFromRow(survivor), true, nil
	}
	if err != nil {
		return admission.Lease{}, false, fmt.Errorf("insert lease: %w", err)
	}
	return leaseFromRow(row), true, nil
}

// ReleaseLease frees a slot: it deletes the lease and decrements the pool under
// the same transaction, so occupancy and the lease record always agree.
// Releasing an already-released lease is a no-op.
func (s *Store) ReleaseLease(ctx context.Context, leaseID string) error {
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.DeleteLease(ctx, leaseID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete lease: %w", err)
		}
		if err := q.ReleaseCapacity(ctx, sqlcgen.ReleaseCapacityParams{
			RuleID: row.RuleID, ScopeKind: row.ScopeKind, ScopeID: row.ScopeID,
		}); err != nil {
			return fmt.Errorf("release capacity: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("storage: release lease %s: %w", leaseID, err)
	}
	return nil
}

// ReleaseHolderLeases frees every lease of one class a holder took, in one
// transaction, restoring each pool's capacity. It is how a request-class lease is
// returned the moment the provider call it guarded returns, rather than held until
// the TTL reaper reclaims it. Releasing a holder that holds none is a no-op.
func (s *Store) ReleaseHolderLeases(ctx context.Context, holder string, class admission.LeaseClass) error {
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListLeasesByHolderClass(ctx, sqlcgen.ListLeasesByHolderClassParams{
			Holder: holder, Class: class.String(),
		})
		if err != nil {
			return fmt.Errorf("list holder leases: %w", err)
		}
		for _, row := range rows {
			if _, err := q.DeleteLease(ctx, row.LeaseID); err != nil {
				return fmt.Errorf("delete lease %s: %w", row.LeaseID, err)
			}
			if err := q.ReleaseCapacity(ctx, sqlcgen.ReleaseCapacityParams{
				RuleID: row.RuleID, ScopeKind: row.ScopeKind, ScopeID: row.ScopeID,
			}); err != nil {
				return fmt.Errorf("release capacity for lease %s: %w", row.LeaseID, err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("storage: release holder leases %s: %w", holder, err)
	}
	return nil
}

// HeartbeatLease extends a live lease's TTL so a long but healthy holder is not
// reaped out from under itself.
func (s *Store) HeartbeatLease(ctx context.Context, leaseID string, expiresAt time.Time) error {
	updated, err := s.q.HeartbeatLease(ctx, sqlcgen.HeartbeatLeaseParams{LeaseID: leaseID, ExpiresAt: expiresAt})
	if err != nil {
		return fmt.Errorf("storage: heartbeat lease %s: %w", leaseID, err)
	}
	if updated == 0 {
		return ErrAdmissionLeaseLost
	}
	return nil
}

// ReapExpiredLeases releases leases whose holder died without releasing,
// restoring capacity under each pool's row lock. It returns how many it reaped so
// a caller can loop until the batch is clear. now and limit bound the sweep.
func (s *Store) ReapExpiredLeases(ctx context.Context, now time.Time, limit int32) (int, error) {
	expired, err := s.q.ListExpiredLeases(ctx, sqlcgen.ListExpiredLeasesParams{ExpiresAt: now, Limit: limit})
	if err != nil {
		return 0, fmt.Errorf("storage: list expired leases: %w", err)
	}
	reaped := 0
	for _, e := range expired {
		released, err := s.releaseExpiredLease(ctx, e.LeaseID, now)
		if err != nil {
			return reaped, err
		}
		if released {
			reaped++
		}
	}
	return reaped, nil
}

// releaseExpiredLease fences cleanup against concurrent renewal and updates
// occupancy only when this transaction actually removed the expired holder.
func (s *Store) releaseExpiredLease(ctx context.Context, leaseID string, cutoff time.Time) (bool, error) {
	released := false
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.DeleteExpiredLease(ctx, sqlcgen.DeleteExpiredLeaseParams{LeaseID: leaseID, ExpiresAt: cutoff})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("delete expired lease: %w", err)
		}
		if err := q.ReleaseCapacity(ctx, sqlcgen.ReleaseCapacityParams{RuleID: row.RuleID, ScopeKind: row.ScopeKind, ScopeID: row.ScopeID}); err != nil {
			return fmt.Errorf("release expired capacity: %w", err)
		}
		released = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("storage: reap lease %s: %w", leaseID, err)
	}
	return released, nil
}

// Reserve records that operation charged rule at scope, returning whether this
// call is the one that charged. ON CONFLICT DO NOTHING means a replay reports
// false and writes nothing, so an already-admitted operation never charges twice.
func (s *Store) Reserve(ctx context.Context, operationID, ruleID string, scope admission.Scope, units int64) (bool, error) {
	n, err := s.q.InsertReservation(ctx, sqlcgen.InsertReservationParams{
		OperationID: operationID, RuleID: ruleID,
		ScopeKind: scope.Kind.String(), ScopeID: scope.ID, Units: units,
	})
	if err != nil {
		return false, fmt.Errorf("storage: reserve %s/%s: %w", operationID, ruleID, err)
	}
	return n == 1, nil
}

// HasReservations reports whether an operation already holds any charge, so a
// replay can short-circuit to Allow.
func (s *Store) HasReservations(ctx context.Context, operationID string) (bool, error) {
	n, err := s.q.CountReservationsForOperation(ctx, operationID)
	if err != nil {
		return false, fmt.Errorf("storage: count reservations %s: %w", operationID, err)
	}
	return n > 0, nil
}

// ParkWait records or refreshes the wait for a deferred operation.
func (s *Store) ParkWait(ctx context.Context, w admission.Wait) error {
	if err := s.q.UpsertWait(ctx, sqlcgen.UpsertWaitParams{
		OperationID: w.OperationID, WorkflowID: w.WorkflowID, OrgID: w.OrgID, Mode: w.Mode,
		RuleID: w.Rule, ScopeKind: w.Scope.Kind.String(), ScopeID: w.Scope.ID,
		Resource: w.Resource, RetryAt: w.RetryAt,
	}); err != nil {
		return fmt.Errorf("storage: park wait %s: %w", w.OperationID, err)
	}
	return nil
}

// ClearWait removes a wait when its operation resumes.
func (s *Store) ClearWait(ctx context.Context, operationID string) error {
	if err := s.q.DeleteWait(ctx, operationID); err != nil {
		return fmt.Errorf("storage: clear wait %s: %w", operationID, err)
	}
	return nil
}

// WaitersForScope returns the operations parked on one freed (rule, scope), so a
// capacity or policy change wakes exactly those.
func (s *Store) WaitersForScope(ctx context.Context, ruleID string, scope admission.Scope) ([]admission.Waiter, error) {
	rows, err := s.q.ListWaitsByScope(ctx, sqlcgen.ListWaitsByScopeParams{
		RuleID: ruleID, ScopeKind: scope.Kind.String(), ScopeID: scope.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: waiters for %s/%s: %w", ruleID, scope, err)
	}
	return waitersFromRows(rows, func(r sqlcgen.ListWaitsByScopeRow) admission.Waiter {
		return admission.Waiter{OperationID: r.OperationID, WorkflowID: r.WorkflowID}
	}), nil
}

// DueWaits returns waits whose timeout has arrived, the durable fallback that
// resumes a parked operation even if its wake signal was lost.
func (s *Store) DueWaits(ctx context.Context, now time.Time, limit int32) ([]admission.Waiter, error) {
	rows, err := s.q.ListDueWaits(ctx, sqlcgen.ListDueWaitsParams{RetryAt: now, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: due waits: %w", err)
	}
	return waitersFromRows(rows, func(r sqlcgen.ListDueWaitsRow) admission.Waiter {
		return admission.Waiter{OperationID: r.OperationID, WorkflowID: r.WorkflowID}
	}), nil
}

// LoadCurrentPolicy returns the current effective-policy snapshot for an org and
// mode: the raw revision document, its epoch, and its revision id. found is false
// when no policy is configured, which the resolver reads as "use platform
// defaults". The document is the caller's to parse (see admission.UnmarshalPolicy);
// storage does not interpret it.
func (s *Store) LoadCurrentPolicy(ctx context.Context, orgID, mode string) (document []byte, epoch int64, policyID string, found bool, err error) {
	row, err := s.q.LoadCurrentPolicy(ctx, sqlcgen.LoadCurrentPolicyParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, "", false, nil
	}
	if err != nil {
		return nil, 0, "", false, fmt.Errorf("storage: load current policy %s/%s: %w", orgID, mode, err)
	}
	return row.Document, row.Epoch, row.PolicyID, true, nil
}

// CurrentPolicyEpoch returns the current epoch and revision id for an org and
// mode, and false when no policy is configured. The admission transaction reads
// this to confirm a cached policy is still current before a decision binds.
func (s *Store) CurrentPolicyEpoch(ctx context.Context, orgID, mode string) (epoch int64, policyID string, ok bool, err error) {
	row, err := s.q.GetCurrentPolicyEpoch(ctx, sqlcgen.GetCurrentPolicyEpochParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("storage: current policy epoch %s/%s: %w", orgID, mode, err)
	}
	return row.Epoch, row.PolicyID, true, nil
}

func leaseFromRow(row sqlcgen.AdmissionLease) admission.Lease {
	return admission.Lease{
		ID: row.LeaseID, Rule: row.RuleID,
		Scope:  admission.Scope{Kind: admission.ParseScopeKind(row.ScopeKind), ID: row.ScopeID},
		Holder: row.Holder, Class: admission.ParseLeaseClass(row.Class), ExpiresAt: row.ExpiresAt,
	}
}

// waitersFromRows maps a query's waiter rows through project, keeping the domain
// type independent of which query produced them.
func waitersFromRows[T any](rows []T, project func(T) admission.Waiter) []admission.Waiter {
	out := make([]admission.Waiter, 0, len(rows))
	for _, r := range rows {
		out = append(out, project(r))
	}
	return out
}
