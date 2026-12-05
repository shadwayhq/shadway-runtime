package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// IntentEventFactory shapes the public execution event for an intent transition,
// from the row that resulted inside the transaction. It runs while database locks
// are held, so it must be pure and do no I/O. Returning ok=false appends nothing —
// a transition with no public event, or a replay the caller does not re-announce.
// The factory owns the whole event, including its dedupe key, so the append is
// idempotent under an at-least-once producer.
type IntentEventFactory func(EffectIntent) (ev outbox.Event, ok bool, err error)

// emitIntentEvent appends the factory's event in the transition's transaction, so
// the intent's new state and the event announcing it commit together or not at
// all. A nil factory is the no-event case.
func emitIntentEvent(ctx context.Context, q *sqlcgen.Queries, intent EffectIntent, emit IntentEventFactory) error {
	if emit == nil {
		return nil
	}
	ev, ok, err := emit(intent)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if _, err := appendEvent(ctx, q, ev); err != nil {
		return fmt.Errorf("append execution event %s: %w", intent.OperationID, err)
	}
	return nil
}

// Effect-intent states. claimed is an authorized-but-undispatched effect,
// executed is dispatched-outcome-unknown, resolved is settled, and abandoned is a
// pre-effect denial that must never dispatch — it replays its recorded code.
const (
	IntentClaimed   = "claimed"
	IntentExecuted  = "executed"
	IntentResolved  = "resolved"
	IntentAbandoned = "abandoned"
)

// EffectIntent is the durable "claim before you act" record for one operation.
type EffectIntent struct {
	OperationID string
	OrgID       string
	Mode        string
	TaskID      string
	Capability  string
	Action      string
	State       string
	ErrorCode   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// AdmitRequest is one effect seeking admission. Addon is the capability family
// the quota is drawn from; WindowStart bounds both the recorded-usage sum and the
// outstanding-intent reservation to the current quota window.
type AdmitRequest struct {
	OperationID string
	OrgID       string
	Mode        string
	TaskID      string
	Capability  string
	Action      string
	Addon       string
	WindowStart time.Time

	// WorkflowID is the DBOS workflow to wake when a platform Defer that parks this
	// effect is later resumed. It is read only by AdmitEffect, on the Defer path, so
	// the plain entitlement admission (AdmitEffectIntent) leaves it empty.
	WorkflowID string

	// Now is the decision time the platform rate and lease TTL are computed against.
	// AdmitEffect reads it; AdmitEffectIntent, which has no time-based rate, ignores
	// it. It is injected, never an ambient clock read, so the time-travel suites can
	// drive admission.
	Now time.Time
}

// EntitlementSnapshot is the locked entitlement state a decision is made against,
// read inside the admission transaction. Found is false when the tenant holds no
// such add-on. Used is recorded usage in the window; Outstanding is the count of
// claimed and executed intents for the family — effects already authorized but
// not yet metered, added to Used so the check reserves quota under concurrency.
type EntitlementSnapshot struct {
	Found                bool
	Status               string
	QuotaUnits           *int64
	Used                 int64
	Outstanding          int64
	PlanQuotaLimit       *int64
	PlanQuotaUsed        int64
	PlanQuotaOutstanding int64
	PlanQuotaUnavailable bool
	// BillingBlocked is true when a live organization's cached Metronome balance
	// is exhausted or Stripe reports it delinquent. Test mode is never blocked.
	BillingBlocked bool
}

// AdmitDecision is the caller's verdict on a snapshot. ErrorCode is the recorded
// denial code when Admit is false, and empty otherwise.
type AdmitDecision struct {
	Admit     bool
	ErrorCode string
}

// AdmitEffectIntent is the atomic admission: it locks the entitlement row, reads
// the quota position, asks decide for a verdict, and records the resulting intent
// — claimed on admission, abandoned (with the denial code) on refusal — all in
// one transaction. The row lock serializes concurrent effects against the same
// add-on's quota, so two sends against a quota of one cannot both be admitted.
//
// decide is a pure predicate over the snapshot; the entitlement policy lives with
// the caller (the entitlements gate), while the atomic read-lock-record boundary
// lives here, the only place that holds the transaction. A replay whose operation
// id already has an intent returns that intent unchanged — the decision is made
// exactly once.
func (s *Store) AdmitEffectIntent(ctx context.Context, req AdmitRequest, decide func(EntitlementSnapshot) AdmitDecision, emit IntentEventFactory) (EffectIntent, error) {
	var out sqlcgen.EffectIntent
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		existing, err := q.GetEffectIntent(ctx, req.OperationID)
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read intent %s: %w", req.OperationID, err)
		}

		snap, err := admissionSnapshot(ctx, q, req)
		if err != nil {
			return err
		}
		decision := decide(snap)
		state, code := IntentClaimed, ""
		if !decision.Admit {
			state, code = IntentAbandoned, decision.ErrorCode
		}

		inserted, err := q.InsertEffectIntent(ctx, sqlcgen.InsertEffectIntentParams{
			OperationID: req.OperationID, OrgID: req.OrgID, Mode: req.Mode,
			TaskID: strPtr(req.TaskID), Capability: req.Capability, Action: req.Action,
			State: state, ErrorCode: code,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// A concurrent admission of the same operation id won the insert; its
			// decision — and its start/denial event — stand. Return the survivor
			// rather than a second effect or a duplicate announcement.
			out, err = q.GetEffectIntent(ctx, req.OperationID)
			if err != nil {
				return fmt.Errorf("read raced intent %s: %w", req.OperationID, err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("insert intent %s: %w", req.OperationID, err)
		}
		out = inserted
		// The admission announces itself in the same transaction: a claimed effect
		// started, a refused one failed before it ran. Only the fresh insert emits,
		// so a replay never re-announces.
		return emitIntentEvent(ctx, q, effectIntentFromRow(inserted), emit)
	})
	if err != nil {
		return EffectIntent{}, fmt.Errorf("storage: admit effect intent %s: %w", req.OperationID, err)
	}
	return effectIntentFromRow(out), nil
}

// admissionSnapshot reads the locked entitlement and, when it is metered, the
// quota position — recorded usage plus outstanding reservations — inside the
// admission transaction.
func admissionSnapshot(ctx context.Context, q *sqlcgen.Queries, req AdmitRequest) (EntitlementSnapshot, error) {
	ent, err := q.GetEntitlementForUpdate(ctx, sqlcgen.GetEntitlementForUpdateParams{
		OrgID: req.OrgID, Mode: req.Mode, Addon: req.Addon,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EntitlementSnapshot{Found: false}, nil
	}
	if err != nil {
		return EntitlementSnapshot{}, fmt.Errorf("lock entitlement %s: %w", req.Addon, err)
	}
	snap := EntitlementSnapshot{Found: true, Status: ent.Status, QuotaUnits: ent.QuotaUnits}
	if ent.QuotaUnits != nil {
		snap.Used, err = q.SumUsageByAddonSince(ctx, sqlcgen.SumUsageByAddonSinceParams{
			OrgID: req.OrgID, Mode: req.Mode, Capability: req.Addon, At: req.WindowStart,
		})
		if err != nil {
			return EntitlementSnapshot{}, fmt.Errorf("sum usage %s: %w", req.Addon, err)
		}
		snap.Outstanding, err = q.CountOutstandingIntentsByAddon(ctx, sqlcgen.CountOutstandingIntentsByAddonParams{
			OrgID: req.OrgID, Mode: req.Mode, Capability: req.Addon, CreatedAt: req.WindowStart,
		})
		if err != nil {
			return EntitlementSnapshot{}, fmt.Errorf("count outstanding intents %s: %w", req.Addon, err)
		}
	}
	if err := sandboxCapabilityQuotaSnapshot(ctx, q, req, &snap); err != nil {
		return EntitlementSnapshot{}, err
	}
	if req.Mode == "live" {
		snap.BillingBlocked, err = q.GetBillingUsageBlocked(ctx, req.OrgID)
		if err != nil {
			return EntitlementSnapshot{}, fmt.Errorf("read billing status: %w", err)
		}
	}
	return snap, nil
}

// sandboxCapabilityQuotaSnapshot takes the verified-owner lock before counting
// completed measurements and outstanding intents across all of that owner's
// Sandbox organizations. This makes concurrent admissions share one ceiling.
func sandboxCapabilityQuotaSnapshot(ctx context.Context, q *sqlcgen.Queries, req AdmitRequest, snap *EntitlementSnapshot) error {
	if req.Mode != "live" {
		return nil
	}
	meter := ""
	switch req.Action {
	case "research.search", "research.find":
		meter = "standard_search_count"
	case "research.deep_search":
		meter = "deep_search_count"
	case "email.send", "mailbox.send", "mailbox.reply":
		meter = "email_sent_count"
	default:
		return nil
	}
	plan, err := q.GetEffectivePlan(ctx, req.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if plan.Plan != string(billingplan.Sandbox) {
		return nil
	}
	if plan.SandboxOwnerHash == nil || plan.SandboxActivatedAt == nil {
		snap.PlanQuotaUnavailable = true
		return nil
	}
	limits, err := decodePlanLimits(plan.Limits)
	if err != nil {
		return err
	}
	var limit int64
	if meter == "email_sent_count" {
		limit = limits.OutboundEmailsPerDay
	} else {
		limit = limits.PeriodQuotas[meter]
	}
	if limit < 1 {
		snap.PlanQuotaUnavailable = true
		return nil
	}
	if err := q.LockSandboxOwner(ctx, *plan.SandboxOwnerHash); err != nil {
		return err
	}
	now, err := q.AdmissionDatabaseTime(ctx)
	if err != nil {
		return err
	}
	var start, end time.Time
	if meter == "email_sent_count" {
		now = now.UTC()
		start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		end = start.Add(24 * time.Hour)
	} else {
		start, end, err = billingplan.SandboxPeriod(*plan.SandboxActivatedAt, now)
		if err != nil {
			snap.PlanQuotaUnavailable = true
			return nil
		}
	}
	used, err := q.SumSandboxMeter(ctx, sqlcgen.SumSandboxMeterParams{OwnerHash: *plan.SandboxOwnerHash, Meter: meter, PeriodStart: start, PeriodEnd: end})
	if err != nil {
		return err
	}
	outstanding, err := q.CountOutstandingSandboxActions(ctx, sqlcgen.CountOutstandingSandboxActionsParams{OwnerHash: *plan.SandboxOwnerHash, Meter: meter, PeriodStart: start, PeriodEnd: end})
	if err != nil {
		return err
	}
	snap.PlanQuotaLimit, snap.PlanQuotaUsed, snap.PlanQuotaOutstanding = &limit, used, outstanding
	return nil
}

// GetEffectIntent reads one intent by its operation id.
func (s *Store) GetEffectIntent(ctx context.Context, operationID string) (EffectIntent, error) {
	row, err := s.q.GetEffectIntent(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EffectIntent{}, ErrNotFound
	}
	if err != nil {
		return EffectIntent{}, fmt.Errorf("storage: get effect intent %s: %w", operationID, err)
	}
	return effectIntentFromRow(row), nil
}

// RecordEffectDispatchTime returns the immutable first attempt time. It runs
// before provider dispatch so a crash cannot move consumption into a new period.
func (s *Store) RecordEffectDispatchTime(ctx context.Context, operationID string, at time.Time) (time.Time, error) {
	if operationID == "" || at.IsZero() {
		return time.Time{}, errors.New("storage: dispatch identity and time required")
	}
	recorded, err := s.q.RecordEffectDispatchTime(ctx, sqlcgen.RecordEffectDispatchTimeParams{OperationID: operationID, DispatchedAt: at.UTC().Truncate(time.Microsecond)})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: record effect dispatch: %w", err)
	}
	if recorded == nil {
		return time.Time{}, errors.New("storage: dispatch time missing")
	}
	return recorded.UTC(), nil
}

// MarkEffectIntentExecuted records that the effect dispatched; the outcome is not
// yet known.
func (s *Store) MarkEffectIntentExecuted(ctx context.Context, operationID string) (EffectIntent, error) {
	return s.markIntent(ctx, "execute", operationID, func() (sqlcgen.EffectIntent, error) {
		return s.q.MarkEffectIntentExecuted(ctx, operationID)
	})
}

// MarkEffectIntentResolved settles the intent terminally with its outcome code
// (empty on success) and announces the outcome in the same transaction: a
// completed execution on success, a failed one on a definitive provider failure.
// State and event commit together, so a resolved intent always carries its event.
func (s *Store) MarkEffectIntentResolved(ctx context.Context, operationID, errorCode string, emit IntentEventFactory) (EffectIntent, error) {
	var out sqlcgen.EffectIntent
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.MarkEffectIntentResolved(ctx, sqlcgen.MarkEffectIntentResolvedParams{
			OperationID: operationID, ErrorCode: errorCode,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("resolve intent %s: %w", operationID, err)
		}
		out = row
		return emitIntentEvent(ctx, q, effectIntentFromRow(row), emit)
	})
	if errors.Is(err, ErrNotFound) {
		return EffectIntent{}, err
	}
	if err != nil {
		return EffectIntent{}, fmt.Errorf("storage: resolve effect intent %s: %w", operationID, err)
	}
	return effectIntentFromRow(out), nil
}

// MarkEffectIntentAbandoned settles a claimed intent that never dispatched,
// persisting why.
func (s *Store) MarkEffectIntentAbandoned(ctx context.Context, operationID, errorCode string) (EffectIntent, error) {
	return s.markIntent(ctx, "abandon", operationID, func() (sqlcgen.EffectIntent, error) {
		return s.q.MarkEffectIntentAbandoned(ctx, sqlcgen.MarkEffectIntentAbandonedParams{
			OperationID: operationID, ErrorCode: errorCode,
		})
	})
}

func (s *Store) markIntent(ctx context.Context, verb, operationID string, run func() (sqlcgen.EffectIntent, error)) (EffectIntent, error) {
	row, err := run()
	if errors.Is(err, pgx.ErrNoRows) {
		return EffectIntent{}, ErrNotFound
	}
	if err != nil {
		return EffectIntent{}, fmt.Errorf("storage: %s effect intent %s: %w", verb, operationID, err)
	}
	return effectIntentFromRow(row), nil
}

func effectIntentFromRow(row sqlcgen.EffectIntent) EffectIntent {
	return EffectIntent{
		OperationID: row.OperationID, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), Capability: row.Capability, Action: row.Action,
		State: row.State, ErrorCode: row.ErrorCode,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
