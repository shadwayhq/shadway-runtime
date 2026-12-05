package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Operation statuses. The runtime owns this lifecycle; a driver's own free-text
// phase (dialing, on_hold, navigating) is separate and has no transition
// meaning. Unlike the browser prototype's monotonic rank, transitions are an
// explicit graph (operationTransitions). This lets a real cycle like
// running to waiting_input to running through, while an illegal jump is rejected.
const (
	OpQueued          = "queued"
	OpRunning         = "running"
	OpWaitingInput    = "waiting_input"
	OpWaitingApproval = "waiting_approval"
	OpPaused          = "paused"
	OpCompleted       = "completed"
	OpFailed          = "failed"
	OpCanceled        = "canceled"
	OpIndeterminate   = "indeterminate"
)

// Run modes for an operation. A loop operation is a driven observe-reason-act loop
// the runner leases and advances; an event operation advances through provider
// webhooks and reconciliation, and is the kind that hosts a live session.
const (
	RunModeLoop  = "loop"
	RunModeEvent = "event"
)

// operationTransitions is the allowed status graph, validated under the row
// lock. Terminal statuses (completed, failed, canceled, indeterminate) are
// absent as keys: nothing leaves them.
var operationTransitions = map[string][]string{
	OpQueued:          {OpRunning, OpCanceled},
	OpRunning:         {OpWaitingInput, OpWaitingApproval, OpPaused, OpCompleted, OpFailed, OpCanceled, OpIndeterminate},
	OpWaitingInput:    {OpRunning, OpCanceled, OpFailed},
	OpWaitingApproval: {OpRunning, OpCanceled, OpFailed},
	OpPaused:          {OpRunning, OpCanceled},
}

// OperationTerminal reports whether a status is a resting state no transition
// leaves.
func OperationTerminal(status string) bool {
	switch status {
	case OpCompleted, OpFailed, OpCanceled, OpIndeterminate:
		return true
	default:
		return false
	}
}

func operationTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	for _, next := range operationTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// Effect statuses and their transition graph. An effect is authorized once,
// dispatched once, and reconciled (never re-dispatched) from an ambiguous
// dispatch. denied and resolved are terminal.
const (
	EffectClaimed       = "claimed"
	EffectAuthorized    = "authorized"
	EffectDenied        = "denied"
	EffectDispatching   = "dispatching"
	EffectExecuted      = "executed"
	EffectIndeterminate = "indeterminate"
	EffectResolved      = "resolved"
)

// Effect resolutions, meaningful only once status is resolved.
const (
	ResolutionApplied    = "applied"
	ResolutionNotApplied = "not_applied"
	ResolutionUnknown    = "unknown"
)

var effectTransitions = map[string][]string{
	EffectClaimed:       {EffectAuthorized, EffectDenied},
	EffectAuthorized:    {EffectDispatching},
	EffectDispatching:   {EffectExecuted, EffectIndeterminate},
	EffectExecuted:      {EffectResolved},
	EffectIndeterminate: {EffectResolved},
}

func effectTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	for _, next := range effectTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// Operation errors callers must match. ErrLeaseLost (declared in browser_runs.go)
// is reused for a lost loop fence.
var (
	// ErrOperationLimit is returned when a claim cannot proceed because the
	// mandate is already at its open-operation cap. It is an authority outcome
	// the caller surfaces to the planner, not an infrastructure failure.
	ErrOperationLimit = errors.New("storage: mandate at open-operation cap")
	// ErrVersionConflict is returned by a CAS-fenced mutation whose expected
	// state_version no longer matches the row: a concurrent writer moved it. The
	// caller must reload and decide whether its change still applies.
	ErrVersionConflict = errors.New("storage: operation state version conflict")
	// ErrIllegalTransition is returned when a mutation asks for a status the
	// current status may not move to. It is a programming error in a driver, not
	// a race, and is never silently absorbed.
	ErrIllegalTransition = errors.New("storage: illegal operation transition")
)

// Operation is one durable-operation record: claim-time identity and authority
// snapshots plus the runtime-owned live state. JSON columns the driver
// interprets (outcome, bounds) stay raw; string arrays are parsed.
type Operation struct {
	ID                  string
	ExecutionKey        string
	OrgID               string
	Mode                string
	TaskID              string
	MandateID           string
	AgentID             string
	Kind                string
	RunMode             string
	Status              string
	Phase               string
	ErrorCode           string
	Objective           string
	ProgressSummary     string
	Facts               []string
	Outcome             []byte
	EvidenceRefs        []string
	AuthorityVersion    string
	Prohibitions        []string
	MaxSpendMinor       int64
	Bounds              []byte
	EffectsClaimed      int
	EffectsExecuted     int
	SpendReservedMinor  int64
	SpendCommittedMinor int64
	StateVersion        int64
	LeaseToken          string
	LeaseExpiresAt      *time.Time
	NextPollAt          *time.Time
	DeadlineAt          *time.Time
	CancelRequestedAt   *time.Time
	PauseRequestedAt    *time.Time
	RequestHash         string
	ParentOperationID   string
	OriginInvocationID  string
	StartedAt           *time.Time
	FinishedAt          *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// OperationEffect is one claimed interaction within an operation.
type OperationEffect struct {
	OperationID      string
	EffectIndex      int
	Kind             string
	Params           []byte
	Consequence      []byte
	AmountMinor      int64
	GuardVerdict     string
	GuardReason      string
	NeedID           string
	AuthorityVersion string
	Status           string
	Resolution       string
	Detail           []byte
	Error            string
	IdempotencyKey   string
	ClaimedAt        time.Time
	DispatchingAt    *time.Time
	ResolvedAt       *time.Time
}

// NewOperation is the operation captured at claim time. The op_ id is minted
// here; everything else is a snapshot the runtime and model may read but never
// rewrite. MaxOpenPerMandate is the fan-out cap the claim enforces atomically at
// mandate scope; <= 0 means uncapped.
type NewOperation struct {
	ExecutionKey      string
	OrgID             string
	Mode              string
	TaskID            string
	MandateID         string
	AgentID           string
	Kind              string
	RunMode           string
	Objective         string
	AuthorityVersion  string
	Prohibitions      []string
	MaxSpendMinor     int64
	Bounds            []byte
	DeadlineAt        *time.Time
	RequestHash       string
	MaxOpenPerMandate int
	// ParentOperationID and OriginInvocationID link a child operation an invocation
	// placed back to the operation that spawned it and the invocation that caused it.
	// Both empty for a top-level operation; backend-owned, never model-authored.
	ParentOperationID  string
	OriginInvocationID string
}

// ClaimOperation inserts the operation when its execution key is absent and
// returns the surviving row either way, plus whether this call inserted it. On a
// genuine insert it also seeds the mandate usage row and raises the mandate's
// open-operation counter under the cap; a claim that would exceed the cap rolls
// back entirely (the operation is not placed) and returns ErrOperationLimit. A
// replay of an already-placed operation gets the original row back and moves no
// counter.
func (s *Store) ClaimOperation(ctx context.Context, n NewOperation) (Operation, bool, error) {
	prohibitions, err := marshalStrings(n.Prohibitions)
	if err != nil {
		return Operation{}, false, fmt.Errorf("storage: claim operation: %w", err)
	}
	bounds := n.Bounds
	if len(bounds) == 0 {
		bounds = []byte("{}")
	}
	cap32 := int32(math.MaxInt32)
	if n.MaxOpenPerMandate > 0 {
		cap32 = int32(n.MaxOpenPerMandate)
	}

	var base sqlcgen.Operation
	var inserted bool
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.ClaimOperation(ctx, sqlcgen.ClaimOperationParams{
			ID: ids.New("op"), ExecutionKey: n.ExecutionKey, OrgID: n.OrgID, Mode: n.Mode,
			TaskID: strPtr(n.TaskID), MandateID: strPtr(n.MandateID), AgentID: strPtr(n.AgentID),
			Kind: n.Kind, RunMode: n.RunMode, Status: OpQueued, Objective: n.Objective,
			AuthorityVersion: n.AuthorityVersion, Prohibitions: prohibitions,
			MaxSpendMinor: n.MaxSpendMinor, Bounds: bounds, DeadlineAt: n.DeadlineAt,
			RequestHash:       n.RequestHash,
			ParentOperationID: strPtrOrNil(n.ParentOperationID), OriginInvocationID: strPtrOrNil(n.OriginInvocationID),
		})
		if err != nil {
			return fmt.Errorf("storage: claim operation %s: %w", n.ExecutionKey, err)
		}
		inserted = row.Inserted
		base = operationBaseFromClaim(row)
		if inserted && n.MandateID != "" {
			if err := q.SeedMandateUsage(ctx, n.MandateID); err != nil {
				return fmt.Errorf("storage: seed mandate usage %s: %w", n.MandateID, err)
			}
			affected, err := q.IncrementOpenOperations(ctx, sqlcgen.IncrementOpenOperationsParams{
				MandateID: n.MandateID, Cap: cap32,
			})
			if err != nil {
				return fmt.Errorf("storage: raise open operations %s: %w", n.MandateID, err)
			}
			if affected == 0 {
				return ErrOperationLimit
			}
		}
		return nil
	})
	if err != nil {
		return Operation{}, false, err
	}
	return operationFromRow(base), inserted, nil
}

// GetOperation reads one operation by its public id.
func (s *Store) GetOperation(ctx context.Context, id string) (Operation, error) {
	row, err := s.q.GetOperation(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil {
		return Operation{}, fmt.Errorf("storage: get operation %s: %w", id, err)
	}
	return operationFromRow(row), nil
}

// GetOperationByExecutionKey resolves the internal at-most-once key back to its
// operation, for a placement replay.
func (s *Store) GetOperationByExecutionKey(ctx context.Context, key string) (Operation, error) {
	row, err := s.q.GetOperationByExecutionKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return Operation{}, ErrNotFound
	}
	if err != nil {
		return Operation{}, fmt.Errorf("storage: get operation by key %s: %w", key, err)
	}
	return operationFromRow(row), nil
}

// ListOperationsByMandate lists a mandate's operations, newest first.
func (s *Store) ListOperationsByMandate(ctx context.Context, mandateID string) ([]Operation, error) {
	rows, err := s.q.ListOperationsByMandate(ctx, strPtr(mandateID))
	if err != nil {
		return nil, fmt.Errorf("storage: list operations for mandate %s: %w", mandateID, err)
	}
	return operationsFromRows(rows), nil
}

// ListOpenOperationsByTask returns a task's non-terminal operations for the
// parent's per-wake snapshot batch.
func (s *Store) ListOpenOperationsByTask(ctx context.Context, orgID, mode, taskID string) ([]Operation, error) {
	rows, err := s.q.ListOpenOperationsByTask(ctx, sqlcgen.ListOpenOperationsByTaskParams{
		OrgID: orgID, Mode: mode, TaskID: strPtr(taskID),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list open operations for task %s: %w", taskID, err)
	}
	return operationsFromRows(rows), nil
}

// OperationFilter narrows a tenant's operation listing to the requested statuses
// (empty means every status) and, when set, one mandate.
type OperationFilter struct {
	Statuses []string
	Mandate  string
}

// ListOperations pages a tenant's operations newest first, over a stable
// (created_at, id) keyset. It fetches one row past limit so the caller can tell
// whether another page follows.
func (s *Store) ListOperations(ctx context.Context, orgID, mode string, filter OperationFilter, limit int32, afterCreated *time.Time, afterID *string) ([]Operation, error) {
	rows, err := s.q.ListOperations(ctx, sqlcgen.ListOperationsParams{
		OrgID: orgID, Mode: mode, Limit: limit,
		Statuses: filter.Statuses, MandateID: strPtrOrNil(filter.Mandate),
		AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list operations: %w", err)
	}
	return operationsFromRows(rows), nil
}

// ListOperationNeeds pages one operation's needs newest first, over a stable
// (requested_at, id) keyset. The caller scopes the parent operation to the tenant
// before this runs; the need rows carry no tenant of their own.
func (s *Store) ListOperationNeeds(ctx context.Context, operationID string, limit int32, afterRequested *time.Time, afterID *string) ([]OperationNeed, error) {
	rows, err := s.q.ListOperationNeeds(ctx, sqlcgen.ListOperationNeedsParams{
		OperationID: operationID, Limit: limit, AfterRequested: afterRequested, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list operation needs %s: %w", operationID, err)
	}
	out := make([]OperationNeed, len(rows))
	for i, row := range rows {
		out[i] = operationNeedFromRow(row)
	}
	return out, nil
}

// ListOrgOperationNeeds pages one tenant's operation needs, newest first.
// statuses empty means any; mandateID empty means every mandate.
func (s *Store) ListOrgOperationNeeds(ctx context.Context, orgID, mode string, statuses []string, mandateID string, limit int32, afterRequested *time.Time, afterID *string) ([]OperationNeed, error) {
	if statuses == nil {
		statuses = []string{}
	}
	rows, err := s.q.ListOrgOperationNeeds(ctx, sqlcgen.ListOrgOperationNeedsParams{
		OrgID: orgID, Mode: mode, Statuses: statuses, MandateID: mandateID,
		PageLimit: limit, AfterRequested: afterRequested, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list org operation needs: %w", err)
	}
	out := make([]OperationNeed, len(rows))
	for i, row := range rows {
		out[i] = operationNeedFromRow(row.OperationNeed)
		out[i].MandateID = deref(row.MandateID)
		out[i].BrowserRunID = deref(row.BrowserRunID)
	}
	return out, nil
}

// LeaseOperations claims a batch of loop-driver operations for one runner pass,
// fenced by token. orgCap <= 0 is uncapped. A positive cap bounds each tenant's
// in-flight loop operations across every worker, not per process: the claim runs
// under a transaction-scoped advisory lock, so two workers sweeping at once cannot
// each see the same headroom and together overshoot it.
func (s *Store) LeaseOperations(ctx context.Context, token string, until, now time.Time, orgCap, limit int) ([]Operation, error) {
	params := sqlcgen.LeaseOperationsParams{
		LeaseToken: token, LeaseUntil: &until, Now: &now,
		OrgCap: int32(orgCap), BatchLimit: int32(limit),
	}
	if orgCap <= 0 {
		rows, err := s.q.LeaseOperations(ctx, params)
		if err != nil {
			return nil, fmt.Errorf("storage: lease operations: %w", err)
		}
		return operationsFromRows(rows), nil
	}
	var rows []sqlcgen.Operation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockOperationLeaseSweep(ctx); err != nil {
			return err
		}
		var err error
		rows, err = q.LeaseOperations(ctx, params)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("storage: lease operations: %w", err)
	}
	return operationsFromRows(rows), nil
}

// LeasePollableOperations claims event-mode operations whose adaptive poll is
// due, fenced by token.
func (s *Store) LeasePollableOperations(ctx context.Context, token string, until, now time.Time, limit int) ([]Operation, error) {
	rows, err := s.q.LeasePollableOperations(ctx, sqlcgen.LeasePollableOperationsParams{
		LeaseToken: token, LeaseUntil: &until, Now: &now, BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: lease pollable operations: %w", err)
	}
	return operationsFromRows(rows), nil
}

// RenewOperationLease extends a lease the caller still holds; a token that no
// longer matches yields ErrLeaseLost.
func (s *Store) RenewOperationLease(ctx context.Context, id, token string, until time.Time) error {
	if token == "" {
		return ErrLeaseLost
	}
	n, err := s.q.RenewOperationLease(ctx, sqlcgen.RenewOperationLeaseParams{
		ID: id, LeaseToken: token, LeaseExpiresAt: &until,
	})
	if err != nil {
		return fmt.Errorf("storage: renew operation lease %s: %w", id, err)
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// ParkOperationLease gives up the caller's lease until a backstop time, for an
// operation waiting on something that will wake it (WakeParkedOperation). The
// sweep re-leases it at until if no wake comes.
func (s *Store) ParkOperationLease(ctx context.Context, id, token string, until time.Time) error {
	if token == "" {
		return ErrLeaseLost
	}
	n, err := s.q.ParkOperationLease(ctx, sqlcgen.ParkOperationLeaseParams{
		ID: id, LeaseToken: token, LeaseExpiresAt: &until,
	})
	if err != nil {
		return fmt.Errorf("storage: park operation lease %s: %w", id, err)
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// WakeParkedOperation makes a parked loop operation leasable now. It reports
// whether the operation was parked; one being driven, settled, or never parked
// is left alone.
func (s *Store) WakeParkedOperation(ctx context.Context, id string) (bool, error) {
	n, err := s.q.WakeParkedOperation(ctx, id)
	if err != nil {
		return false, fmt.Errorf("storage: wake parked operation %s: %w", id, err)
	}
	return n > 0, nil
}

// OpFence carries the caller's proof of ownership for a fenced mutation. A loop
// driver presents Token (the lease); an event driver or service call presents
// Version (the state_version it read). At least one must be set. An unfenced
// operation mutation is refused.
type OpFence struct {
	Token   string
	Version *int64
}

// OpEventWrite is one row to append to the operation's event log inside the
// mutation that produced it. SourceID, when set, dedupes a provider event across
// redeliveries; ParentWake marks an event the parent must be woken for.
type OpEventWrite struct {
	Kind             string
	Data             []byte
	AuthorityVersion string
	SourceID         string
	ParentWake       bool
}

// OpAdvance is the set of field changes a fenced transition writes. A nil
// pointer leaves a field unchanged; Status "" keeps the current status. Bounds
// and Outcome are raw JSON overrides (nil = keep). ReleaseLease clears the loop
// fence when an operation parks or settles. SetNextPoll distinguishes "schedule
// a poll" from "leave the schedule alone".
type OpAdvance struct {
	Status           string
	Phase            *string
	ErrorCode        *string
	ProgressSummary  *string
	Facts            []string
	SetFacts         bool
	Outcome          []byte
	EvidenceRefs     []string
	SetEvidenceRefs  bool
	AuthorityVersion *string
	Prohibitions     []string
	SetProhibitions  bool
	MaxSpendMinor    *int64
	Bounds           []byte
	NextPollAt       *time.Time
	SetNextPoll      bool
	StartedAt        *time.Time
	FinishedAt       *time.Time
	ReleaseLease     bool
	Events           []OpEventWrite
}

// AdvanceOperation applies a validated, fenced transition and appends its events
// in one transaction. It rejects a lost fence (ErrLeaseLost / ErrVersionConflict)
// and an illegal transition (ErrIllegalTransition) before writing anything, bumps
// state_version, and decrements the mandate's open-operation counter when the
// operation first reaches a terminal status.
func (s *Store) AdvanceOperation(ctx context.Context, id string, fence OpFence, a OpAdvance) (Operation, error) {
	var out sqlcgen.Operation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		status := cur.Status
		if a.Status != "" && a.Status != cur.Status {
			if !operationTransitionAllowed(cur.Status, a.Status) {
				return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, cur.Status, a.Status)
			}
			status = a.Status
		}
		params := advanceParams(cur, status, a)
		out, err = q.UpdateOperation(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: update operation %s: %w", id, err)
		}
		if err := appendEvents(ctx, q, id, cur.AuthorityVersion, a.Events); err != nil {
			return err
		}
		if !OperationTerminal(cur.Status) && OperationTerminal(status) && cur.MandateID != nil {
			if err := q.DecrementOpenOperations(ctx, *cur.MandateID); err != nil {
				return fmt.Errorf("storage: release open operation %s: %w", id, err)
			}
		}
		return nil
	})
	if err != nil {
		return Operation{}, err
	}
	return operationFromRow(out), nil
}

// EffectClaim is one effect proposed for authorization, claimed before dispatch.
// Status is the effect's initial state (claimed, or authorized when the guard
// cleared it inline). AmountMinor > 0 reserves mandate spend atomically; a claim
// whose reservation would exceed the cap is refused (reserved=false) and no
// effect row is written.
type EffectClaim struct {
	Kind             string
	Params           []byte
	Consequence      []byte
	AmountMinor      int64
	GuardVerdict     string
	GuardReason      string
	NeedID           string
	AuthorityVersion string
	Status           string
	ProgressSummary  *string
	Event            OpEventWrite
}

// ClaimOperationEffect reserves budget and inserts one effect under the
// operation row lock. Claiming, not succeeding, consumes the step count; money is
// reserved (not committed) here and released or committed at settle. The bool
// reports whether the reservation succeeded: false means the mandate, or the
// workspace's monthly limit, had insufficient remaining spend and nothing was
// written, so the caller denies the effect rather than claiming it. The
// returned effect then carries only GuardReason, SpendDeniedMandate or
// SpendDeniedWorkspace, for the caller's denial.
func (s *Store) ClaimOperationEffect(ctx context.Context, id string, fence OpFence, c EffectClaim) (Operation, OperationEffect, bool, error) {
	initial := c.Status
	if initial == "" {
		initial = EffectClaimed
	}
	var (
		outOp   sqlcgen.Operation
		outEff  sqlcgen.OperationEffect
		ok      bool
		refused string
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		var hold *orgSpendHold
		if c.AmountMinor > 0 && cur.MandateID != nil {
			hold, refused, err = reserveSpend(ctx, q, cur, c.AmountMinor)
			if err != nil {
				return err
			}
			if refused != "" {
				ok = false
				return nil // nothing written; caller denies
			}
		}
		outEff, err = q.ClaimOperationEffect(ctx, sqlcgen.ClaimOperationEffectParams{
			OperationID: id, Kind: c.Kind, Params: jsonOrEmptyObject(c.Params),
			Consequence: jsonOrEmptyObject(c.Consequence), AmountMinor: c.AmountMinor,
			GuardVerdict: c.GuardVerdict, GuardReason: c.GuardReason,
			NeedID: strPtr(c.NeedID), AuthorityVersion: c.AuthorityVersion, Status: initial,
		})
		if err != nil {
			return fmt.Errorf("storage: claim operation effect %s: %w", id, err)
		}
		if err := stampSpendHold(ctx, q, &outEff, hold); err != nil {
			return err
		}
		adv := OpAdvance{ProgressSummary: c.ProgressSummary, Events: eventsOf(c.Event)}
		params := advanceParams(cur, cur.Status, adv)
		params.EffectsClaimed = cur.EffectsClaimed + 1
		params.SpendReservedMinor = cur.SpendReservedMinor + c.AmountMinor
		outOp, err = q.UpdateOperation(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: update operation on claim %s: %w", id, err)
		}
		if err := appendEvents(ctx, q, id, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return Operation{}, OperationEffect{}, false, err
	}
	if !ok {
		return Operation{}, OperationEffect{GuardReason: refused}, false, nil
	}
	return operationFromRow(outOp), operationEffectFromRow(outEff), true, nil
}

// MarkOperationEffectDispatching moves an authorized effect to dispatching under
// the fence: the durable record that a dispatch is about to happen, so a crash
// mid-dispatch is reconciled rather than repeated. It rejects an effect that is
// not currently authorized.
func (s *Store) MarkOperationEffectDispatching(ctx context.Context, id string, fence OpFence, effectIndex int, at time.Time) (OperationEffect, error) {
	var out sqlcgen.OperationEffect
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := lockOperation(ctx, q, id, fence); err != nil {
			return err
		}
		eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{
			OperationID: id, EffectIndex: int32(effectIndex),
		})
		if err != nil {
			return fmt.Errorf("storage: lock effect %s/%d: %w", id, effectIndex, err)
		}
		if !effectTransitionAllowed(eff.Status, EffectDispatching) {
			return fmt.Errorf("%w: effect %s -> %s", ErrIllegalTransition, eff.Status, EffectDispatching)
		}
		out, err = q.UpdateOperationEffect(ctx, effectUpdateParams(eff, EffectDispatching, eff.Resolution, &at, eff.ResolvedAt))
		if err != nil {
			return fmt.Errorf("storage: mark effect dispatching %s/%d: %w", id, effectIndex, err)
		}
		return nil
	})
	if err != nil {
		return OperationEffect{}, err
	}
	return operationEffectFromRow(out), nil
}

// EffectSettle records an effect's outcome. Status is the effect's new state
// (executed, indeterminate, or resolved); Resolution (applied, not_applied,
// unknown) is meaningful when resolving. On applied the reserved amount is
// committed; on not_applied it is released; on unknown it stays reserved until
// reconciliation. MarkExecuted bumps the operation's executed-effect count.
type EffectSettle struct {
	EffectIndex     int
	Status          string
	Resolution      string
	Detail          []byte
	Error           string
	MarkExecuted    bool
	ProgressSummary *string
	Event           OpEventWrite
}

// SettleOperationEffect applies an effect outcome and its money movement under
// the fence, atomically with an event append. It rejects an illegal effect
// transition before writing.
func (s *Store) SettleOperationEffect(ctx context.Context, id string, fence OpFence, st EffectSettle) (Operation, OperationEffect, error) {
	var (
		outOp  sqlcgen.Operation
		outEff sqlcgen.OperationEffect
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{
			OperationID: id, EffectIndex: int32(st.EffectIndex),
		})
		if err != nil {
			return fmt.Errorf("storage: lock effect %s/%d: %w", id, st.EffectIndex, err)
		}
		if !effectTransitionAllowed(eff.Status, st.Status) {
			return fmt.Errorf("%w: effect %s -> %s", ErrIllegalTransition, eff.Status, st.Status)
		}
		var resolvedAt *time.Time
		if st.Status == EffectResolved {
			now := time.Now().UTC()
			resolvedAt = &now
		}
		params := effectUpdateParams(eff, st.Status, st.Resolution, eff.DispatchingAt, resolvedAt)
		params.Detail = jsonOrEmptyObject(st.Detail)
		params.Error = st.Error
		outEff, err = q.UpdateOperationEffect(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: settle effect %s/%d: %w", id, st.EffectIndex, err)
		}

		reserved := cur.SpendReservedMinor
		committed := cur.SpendCommittedMinor
		if st.Status == EffectResolved && eff.AmountMinor > 0 && cur.MandateID != nil {
			switch st.Resolution {
			case ResolutionApplied:
				if err := q.CommitMandateSpend(ctx, sqlcgen.CommitMandateSpendParams{
					MandateID: *cur.MandateID, Amount: eff.AmountMinor,
				}); err != nil {
					return fmt.Errorf("storage: commit mandate spend %s: %w", id, err)
				}
				if err := settleOrgMonthSpend(ctx, q, cur, eff, true); err != nil {
					return err
				}
				reserved -= eff.AmountMinor
				committed += eff.AmountMinor
			case ResolutionNotApplied:
				if err := q.ReleaseMandateSpend(ctx, sqlcgen.ReleaseMandateSpendParams{
					MandateID: *cur.MandateID, Amount: eff.AmountMinor,
				}); err != nil {
					return fmt.Errorf("storage: release mandate spend %s: %w", id, err)
				}
				if err := settleOrgMonthSpend(ctx, q, cur, eff, false); err != nil {
					return err
				}
				reserved -= eff.AmountMinor
			}
			// ResolutionUnknown keeps the reservation until reconciliation.
		}
		if reserved < 0 {
			reserved = 0
		}

		adv := OpAdvance{ProgressSummary: st.ProgressSummary, Events: eventsOf(st.Event)}
		params2 := advanceParams(cur, cur.Status, adv)
		params2.SpendReservedMinor = reserved
		params2.SpendCommittedMinor = committed
		if st.MarkExecuted {
			params2.EffectsExecuted = cur.EffectsExecuted + 1
		}
		outOp, err = q.UpdateOperation(ctx, params2)
		if err != nil {
			return fmt.Errorf("storage: update operation on settle %s: %w", id, err)
		}
		if err := appendEvents(ctx, q, id, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return Operation{}, OperationEffect{}, err
	}
	return operationFromRow(outOp), operationEffectFromRow(outEff), nil
}

// GetOperationEffect reads one effect by its index at any status, for a caller that
// needs a settled row the reconciliation scan omits (a denied or resolved effect).
func (s *Store) GetOperationEffect(ctx context.Context, id string, effectIndex int) (OperationEffect, error) {
	row, err := s.q.GetOperationEffect(ctx, sqlcgen.GetOperationEffectParams{
		OperationID: id, EffectIndex: int32(effectIndex),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationEffect{}, ErrNotFound
	}
	if err != nil {
		return OperationEffect{}, fmt.Errorf("storage: get operation effect %s/%d: %w", id, effectIndex, err)
	}
	return operationEffectFromRow(row), nil
}

// ListRecentOperationEffects returns up to limit of an operation's newest
// effects, newest first, at any status.
func (s *Store) ListRecentOperationEffects(ctx context.Context, id string, limit int) ([]OperationEffect, error) {
	rows, err := s.q.ListRecentOperationEffects(ctx, sqlcgen.ListRecentOperationEffectsParams{
		OperationID: id, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list recent effects %s: %w", id, err)
	}
	out := make([]OperationEffect, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationEffectFromRow(row))
	}
	return out, nil
}

// ListUnresolvedOperationEffects returns an operation's effects that are not yet
// resolved, newest first. A driver reads it on takeover to reconcile the last
// dispatch instead of repeating it.
func (s *Store) ListUnresolvedOperationEffects(ctx context.Context, id string) ([]OperationEffect, error) {
	rows, err := s.q.ListUnresolvedOperationEffects(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("storage: list unresolved effects %s: %w", id, err)
	}
	out := make([]OperationEffect, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationEffectFromRow(row))
	}
	return out, nil
}

// RequestOperationCancel stamps the cancel request exactly once and returns the
// operation. A terminal operation is returned untouched, because cancelling a
// finished operation is a no-op, not an error. Unfenced on purpose: cancel must
// not depend on a live runner holding the lease.
func (s *Store) RequestOperationCancel(ctx context.Context, id string) (Operation, error) {
	row, err := s.q.RequestOperationCancel(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.GetOperation(ctx, id)
	}
	if err != nil {
		return Operation{}, fmt.Errorf("storage: request operation cancel %s: %w", id, err)
	}
	return operationFromRow(row), nil
}

// CancelOperationsByTask stamps a cancel request on every non-terminal operation
// a task owns and returns their ids. Idempotent for an already-cancelled row.
func (s *Store) CancelOperationsByTask(ctx context.Context, taskID string) ([]string, error) {
	ids, err := s.q.CancelOperationsByTask(ctx, strPtr(taskID))
	if err != nil {
		return nil, fmt.Errorf("storage: cancel operations for task %s: %w", taskID, err)
	}
	return ids, nil
}

// CancelChildOperations stamps a cancel request on every non-terminal child a parent
// operation placed, returning their ids so the caller can cascade the stop.
func (s *Store) CancelChildOperations(ctx context.Context, parentOperationID string) ([]string, error) {
	ids, err := s.q.CancelChildOperations(ctx, strPtr(parentOperationID))
	if err != nil {
		return nil, fmt.Errorf("storage: cancel child operations of %s: %w", parentOperationID, err)
	}
	return ids, nil
}

// RequestOperationPause stamps a pause request exactly once on a live operation.
func (s *Store) RequestOperationPause(ctx context.Context, id string) (Operation, error) {
	row, err := s.q.RequestOperationPause(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.GetOperation(ctx, id)
	}
	if err != nil {
		return Operation{}, fmt.Errorf("storage: request operation pause %s: %w", id, err)
	}
	return operationFromRow(row), nil
}

// OperationCommand is one desired provider call the runner executes outside any
// transaction. A mutation only enqueues it; the command sweep runs it
// idempotently and records the result in a fresh mutation, so a provider timeout
// never holds a transaction open and a retried mutation never repeats the call.
type OperationCommand struct {
	ID          string
	OperationID string
	Kind        string
	Payload     []byte
	Status      string
	Attempts    int
	LastError   string
}

// EnqueueOperationCommand records a desired provider command under its
// deterministic id. The bool reports whether this call inserted the row; a
// duplicate id (the same command already enqueued) inserts nothing and returns
// false, which is the enqueue idempotency, not an error.
func (s *Store) EnqueueOperationCommand(ctx context.Context, id, operationID, kind string, payload []byte) (OperationCommand, bool, error) {
	row, err := s.q.EnqueueOperationCommand(ctx, sqlcgen.EnqueueOperationCommandParams{
		ID: id, OperationID: operationID, Kind: kind, Payload: jsonOrEmptyObject(payload),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationCommand{}, false, nil
	}
	if err != nil {
		return OperationCommand{}, false, fmt.Errorf("storage: enqueue operation command %s: %w", id, err)
	}
	return operationCommandFromRow(row), true, nil
}

// ClaimPendingOperationCommands leases a batch of pending commands for one
// executor pass, oldest first, bumping each attempt count. skip locked lets
// concurrent sweeps divide the work.
func (s *Store) ClaimPendingOperationCommands(ctx context.Context, limit int) ([]OperationCommand, error) {
	rows, err := s.q.ClaimPendingOperationCommands(ctx, int32(limit))
	if err != nil {
		return nil, fmt.Errorf("storage: claim pending operation commands: %w", err)
	}
	out := make([]OperationCommand, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationCommandFromRow(row))
	}
	return out, nil
}

// MarkOperationCommandSent records a command the provider accepted.
func (s *Store) MarkOperationCommandSent(ctx context.Context, id string) error {
	if err := s.q.MarkOperationCommandSent(ctx, id); err != nil {
		return fmt.Errorf("storage: mark operation command sent %s: %w", id, err)
	}
	return nil
}

// MarkOperationCommandFailed records a failed attempt. The command stays pending
// for a later sweep until attempts reach maxAttempts, then it is failed for good.
func (s *Store) MarkOperationCommandFailed(ctx context.Context, id string, maxAttempts int, lastErr string) error {
	if err := s.q.MarkOperationCommandFailed(ctx, sqlcgen.MarkOperationCommandFailedParams{
		ID: id, MaxAttempts: int32(maxAttempts), LastError: lastErr,
	}); err != nil {
		return fmt.Errorf("storage: mark operation command failed %s: %w", id, err)
	}
	return nil
}

// SupersedePendingOperationCommands retires an operation's older pending commands
// of a kind, keeping the replacement identified by keepID.
func (s *Store) SupersedePendingOperationCommands(ctx context.Context, operationID, kind, keepID string) error {
	if err := s.q.SupersedePendingOperationCommands(ctx, sqlcgen.SupersedePendingOperationCommandsParams{
		OperationID: operationID, Kind: kind, ID: keepID,
	}); err != nil {
		return fmt.Errorf("storage: supersede pending operation commands %s/%s: %w", operationID, kind, err)
	}
	return nil
}

// UndeliveredWake is one parent-wake event the delivery sweep must route to its
// task.
type UndeliveredWake struct {
	OperationID   string
	Seq           int64
	Kind          string
	Data          []byte
	TaskID        string
	OperationKind string
	OrgID         string
	Mode          string
	// ParentOperationID is set when the settling operation is a child an invocation
	// placed. Its wake folds into the parent operation rather than routing to the
	// task, so the parent driver can deliver the outcome into its live session.
	ParentOperationID string
}

// ListUndeliveredWakes returns parent-wake events not yet routed, oldest first.
func (s *Store) ListUndeliveredWakes(ctx context.Context, limit int) ([]UndeliveredWake, error) {
	rows, err := s.q.ListUndeliveredWakes(ctx, int32(limit))
	if err != nil {
		return nil, fmt.Errorf("storage: list undelivered operation wakes: %w", err)
	}
	out := make([]UndeliveredWake, 0, len(rows))
	for _, r := range rows {
		out = append(out, UndeliveredWake{
			OperationID: r.OperationID, Seq: r.Seq, Kind: r.Kind, Data: r.Data,
			TaskID: derefStr(r.TaskID), OperationKind: r.OperationKind,
			OrgID: r.OrgID, Mode: r.Mode, ParentOperationID: derefStr(r.ParentOperationID),
		})
	}
	return out, nil
}

// MarkOperationWakeDelivered stamps a parent wake as routed; idempotent.
func (s *Store) MarkOperationWakeDelivered(ctx context.Context, id string, seq int64) error {
	if _, err := s.q.MarkOperationEventWakeDelivered(ctx, sqlcgen.MarkOperationEventWakeDeliveredParams{
		OperationID: id, Seq: seq,
	}); err != nil {
		return fmt.Errorf("storage: mark operation wake delivered %s/%d: %w", id, seq, err)
	}
	return nil
}

// MandateUsage is the mandate-scope reservation and fan-out counters.
type MandateUsage struct {
	MandateID      string
	ReservedMinor  int64
	CommittedMinor int64
	OpenOperations int
}

// GetMandateUsage reads the current counters.
func (s *Store) GetMandateUsage(ctx context.Context, mandateID string) (MandateUsage, error) {
	row, err := s.q.GetMandateUsage(ctx, mandateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return MandateUsage{}, ErrNotFound
	}
	if err != nil {
		return MandateUsage{}, fmt.Errorf("storage: get mandate usage %s: %w", mandateID, err)
	}
	return MandateUsage{
		MandateID: row.MandateID, ReservedMinor: row.ReservedMinor,
		CommittedMinor: row.CommittedMinor, OpenOperations: int(row.OpenOperations),
	}, nil
}

// lockOperation locks the operation row and verifies the caller's fence. A loop
// fence checks token equality (a takeover always rewrites the token, so a match
// proves no successor even past the lease clock); a CAS fence checks the
// state_version the caller read. An unfenced call is refused.
func lockOperation(ctx context.Context, q *sqlcgen.Queries, id string, fence OpFence) (sqlcgen.Operation, error) {
	if fence.Token == "" && fence.Version == nil {
		return sqlcgen.Operation{}, ErrLeaseLost
	}
	cur, err := q.GetOperationForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.Operation{}, ErrNotFound
	}
	if err != nil {
		return sqlcgen.Operation{}, fmt.Errorf("storage: lock operation %s: %w", id, err)
	}
	if fence.Token != "" && cur.LeaseToken != fence.Token {
		return sqlcgen.Operation{}, ErrLeaseLost
	}
	if fence.Version != nil && cur.StateVersion != *fence.Version {
		return sqlcgen.Operation{}, ErrVersionConflict
	}
	return cur, nil
}

// advanceParams builds the full UpdateOperation param set from the current row
// and an OpAdvance's overrides, bumping state_version by one.
func advanceParams(cur sqlcgen.Operation, status string, a OpAdvance) sqlcgen.UpdateOperationParams {
	p := sqlcgen.UpdateOperationParams{
		ID: cur.ID, Status: status,
		Phase:               cur.Phase,
		ErrorCode:           cur.ErrorCode,
		ProgressSummary:     cur.ProgressSummary,
		Facts:               cur.Facts,
		Outcome:             cur.Outcome,
		EvidenceRefs:        cur.EvidenceRefs,
		AuthorityVersion:    cur.AuthorityVersion,
		Prohibitions:        cur.Prohibitions,
		MaxSpendMinor:       cur.MaxSpendMinor,
		Bounds:              cur.Bounds,
		EffectsClaimed:      cur.EffectsClaimed,
		EffectsExecuted:     cur.EffectsExecuted,
		SpendReservedMinor:  cur.SpendReservedMinor,
		SpendCommittedMinor: cur.SpendCommittedMinor,
		StateVersion:        cur.StateVersion + 1,
		LeaseToken:          cur.LeaseToken,
		LeaseExpiresAt:      cur.LeaseExpiresAt,
		NextPollAt:          cur.NextPollAt,
		CancelRequestedAt:   cur.CancelRequestedAt,
		PauseRequestedAt:    cur.PauseRequestedAt,
		StartedAt:           cur.StartedAt,
		FinishedAt:          cur.FinishedAt,
	}
	if a.Phase != nil {
		p.Phase = *a.Phase
	}
	if a.ErrorCode != nil {
		p.ErrorCode = *a.ErrorCode
	}
	if a.ProgressSummary != nil {
		p.ProgressSummary = *a.ProgressSummary
	}
	if a.SetFacts {
		p.Facts = mustMarshalStrings(a.Facts)
	}
	if a.Outcome != nil {
		p.Outcome = a.Outcome
	}
	if a.SetEvidenceRefs {
		p.EvidenceRefs = mustMarshalStrings(a.EvidenceRefs)
	}
	if a.AuthorityVersion != nil {
		p.AuthorityVersion = *a.AuthorityVersion
	}
	if a.SetProhibitions {
		p.Prohibitions = mustMarshalStrings(a.Prohibitions)
	}
	if a.MaxSpendMinor != nil {
		p.MaxSpendMinor = *a.MaxSpendMinor
	}
	if a.Bounds != nil {
		p.Bounds = a.Bounds
	}
	if a.SetNextPoll {
		p.NextPollAt = a.NextPollAt
	}
	if a.StartedAt != nil && cur.StartedAt == nil {
		p.StartedAt = a.StartedAt
	}
	if a.FinishedAt != nil && cur.FinishedAt == nil {
		p.FinishedAt = a.FinishedAt
	}
	if a.ReleaseLease {
		p.LeaseToken = ""
		p.LeaseExpiresAt = nil
	}
	return p
}

// ReleaseOperationLease gives up a lease without changing status. A driver
// that held its lease while an operation waited on a need calls it when it
// stops waiting in place: the operation stays parked, and whoever answers the
// need makes it leasable again.
func (s *Store) ReleaseOperationLease(ctx context.Context, id string, fence OpFence) (Operation, error) {
	var out sqlcgen.Operation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		out, err = q.UpdateOperation(ctx, advanceParams(cur, cur.Status, OpAdvance{ReleaseLease: true}))
		if err != nil {
			return fmt.Errorf("storage: release operation lease %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return Operation{}, err
	}
	return operationFromRow(out), nil
}

func effectUpdateParams(eff sqlcgen.OperationEffect, status, resolution string, dispatchingAt, resolvedAt *time.Time) sqlcgen.UpdateOperationEffectParams {
	return sqlcgen.UpdateOperationEffectParams{
		OperationID: eff.OperationID, EffectIndex: eff.EffectIndex,
		Status: status, Resolution: resolution,
		GuardVerdict: eff.GuardVerdict, GuardReason: eff.GuardReason,
		NeedID: eff.NeedID, Detail: eff.Detail, Error: eff.Error,
		DispatchingAt: dispatchingAt, ResolvedAt: resolvedAt,
	}
}

// appendEvents inserts each event under the operation lock the caller holds. A
// provider-sourced event whose source_id was already seen returns no row and is
// skipped. That is the ingest idempotency, not an error.
func appendEvents(ctx context.Context, q *sqlcgen.Queries, id, authorityVersion string, events []OpEventWrite) error {
	for _, ev := range events {
		version := ev.AuthorityVersion
		if version == "" {
			version = authorityVersion
		}
		_, err := q.InsertOperationEvent(ctx, sqlcgen.InsertOperationEventParams{
			OperationID: id, Kind: ev.Kind, Data: jsonOrEmptyObject(ev.Data),
			AuthorityVersion: version, SourceID: strPtr(ev.SourceID), ParentWake: ev.ParentWake,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue // duplicate source_id: already ingested
		}
		if err != nil {
			return fmt.Errorf("storage: append operation event %s: %w", id, err)
		}
	}
	return nil
}

func eventsOf(ev OpEventWrite) []OpEventWrite {
	if ev.Kind == "" {
		return nil
	}
	return []OpEventWrite{ev}
}

func jsonOrEmptyObject(raw []byte) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return raw
}

func mustMarshalStrings(vals []string) []byte {
	// marshalStrings only errors on an unencodable value; a []string never is.
	b, _ := marshalStrings(vals)
	return b
}

func operationsFromRows(rows []sqlcgen.Operation) []Operation {
	out := make([]Operation, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationFromRow(row))
	}
	return out
}

func operationFromRow(row sqlcgen.Operation) Operation {
	return Operation{
		ID: row.ID, ExecutionKey: row.ExecutionKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), MandateID: derefStr(row.MandateID), AgentID: derefStr(row.AgentID),
		Kind: row.Kind, RunMode: row.RunMode, Status: row.Status, Phase: row.Phase,
		ErrorCode: row.ErrorCode, Objective: row.Objective, ProgressSummary: row.ProgressSummary,
		Facts: unmarshalStrings(row.Facts), Outcome: row.Outcome, EvidenceRefs: unmarshalStrings(row.EvidenceRefs),
		AuthorityVersion: row.AuthorityVersion, Prohibitions: unmarshalStrings(row.Prohibitions),
		MaxSpendMinor: row.MaxSpendMinor, Bounds: row.Bounds,
		EffectsClaimed: int(row.EffectsClaimed), EffectsExecuted: int(row.EffectsExecuted),
		SpendReservedMinor: row.SpendReservedMinor, SpendCommittedMinor: row.SpendCommittedMinor,
		StateVersion: row.StateVersion, LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		NextPollAt: row.NextPollAt, DeadlineAt: row.DeadlineAt,
		CancelRequestedAt: row.CancelRequestedAt, PauseRequestedAt: row.PauseRequestedAt,
		RequestHash:       row.RequestHash,
		ParentOperationID: derefStr(row.ParentOperationID), OriginInvocationID: derefStr(row.OriginInvocationID),
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func operationEffectFromRow(row sqlcgen.OperationEffect) OperationEffect {
	return OperationEffect{
		OperationID: row.OperationID, EffectIndex: int(row.EffectIndex), Kind: row.Kind,
		Params: row.Params, Consequence: row.Consequence, AmountMinor: row.AmountMinor,
		GuardVerdict: row.GuardVerdict, GuardReason: row.GuardReason, NeedID: derefStr(row.NeedID),
		AuthorityVersion: row.AuthorityVersion, Status: row.Status, Resolution: row.Resolution,
		Detail: row.Detail, Error: row.Error, IdempotencyKey: derefStr(row.IdempotencyKey),
		ClaimedAt: row.ClaimedAt, DispatchingAt: row.DispatchingAt, ResolvedAt: row.ResolvedAt,
	}
}

func operationCommandFromRow(row sqlcgen.OperationCommand) OperationCommand {
	return OperationCommand{
		ID: row.ID, OperationID: row.OperationID, Kind: row.Kind, Payload: row.Payload,
		Status: row.Status, Attempts: int(row.Attempts), LastError: row.LastError,
	}
}

// operationBaseFromClaim strips ClaimOperationRow's trailing inserted flag so one
// mapper serves every query shape.
func operationBaseFromClaim(row sqlcgen.ClaimOperationRow) sqlcgen.Operation {
	return sqlcgen.Operation{
		ID: row.ID, ExecutionKey: row.ExecutionKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: row.TaskID, MandateID: row.MandateID, AgentID: row.AgentID,
		Kind: row.Kind, RunMode: row.RunMode, Status: row.Status, Phase: row.Phase,
		ErrorCode: row.ErrorCode, Objective: row.Objective, ProgressSummary: row.ProgressSummary,
		Facts: row.Facts, Outcome: row.Outcome, EvidenceRefs: row.EvidenceRefs,
		AuthorityVersion: row.AuthorityVersion, Prohibitions: row.Prohibitions,
		MaxSpendMinor: row.MaxSpendMinor, Bounds: row.Bounds,
		EffectsClaimed: row.EffectsClaimed, EffectsExecuted: row.EffectsExecuted,
		SpendReservedMinor: row.SpendReservedMinor, SpendCommittedMinor: row.SpendCommittedMinor,
		StateVersion: row.StateVersion, LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		NextPollAt: row.NextPollAt, DeadlineAt: row.DeadlineAt,
		CancelRequestedAt: row.CancelRequestedAt, PauseRequestedAt: row.PauseRequestedAt,
		RequestHash:        row.RequestHash,
		ParentOperationID:  row.ParentOperationID,
		OriginInvocationID: row.OriginInvocationID,
		StartedAt:          row.StartedAt, FinishedAt: row.FinishedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
