package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrNeedNotPending is returned when an answer or expiry targets a need that is
// already resolved. It is the idempotency signal, not a failure: a redelivered
// answer or a poll racing an answer both land here and the caller no-ops.
var ErrNeedNotPending = errors.New("storage: operation need not pending")

// ErrNeedPending is returned when a new need cannot be opened because the
// operation already has a pending one. Only one need is open per operation at a
// time (the one-pending unique index), so a live action that wants approval or
// input while another still waits is told to wait its turn rather than racing.
var ErrNeedPending = errors.New("storage: operation already has a pending need")

// OperationNeed is one open ask an operation is blocked on: an input, an approval
// of a pending effect, or a commitment decision. It carries its own expires_at so
// a hold can lapse without ending the operation. EffectIndex, when set, is the
// effect the answer authorizes or denies; ActionDigest binds the answer to that
// exact effect so a stale or redirected decision cannot apply to a different one.
type OperationNeed struct {
	ID           string
	OperationID  string
	Kind         string
	Status       string
	EffectIndex  *int
	Question     string
	Fields       []byte
	ActionDigest string
	Decision     []byte
	RequestedAt  time.Time
	ExpiresAt    *time.Time
	AnsweredAt   *time.Time
	// MandateID is the mandate the need's operation works for. Workspace
	// listings and need events fill it; elsewhere the caller already knows the
	// operation.
	MandateID string
	// BrowserRunID is the browser run waiting on the need, for a step on a
	// website. Only workspace listings fill it.
	BrowserRunID string
}

// Operation need kinds and statuses.
const (
	NeedApproval   = "approval"
	NeedInput      = "input"
	NeedCommitment = "commitment"

	NeedPending  = "pending"
	NeedAnswered = "answered"
	NeedExpired  = "expired"
	NeedCanceled = "canceled"
)

// OpenNeed opens a need and parks its operation in one fenced write. The operation
// moves to Status (waiting_input or waiting_approval), the lease is released, a
// parent-wake event is appended, and when EffectIndex is set the effect it gates is
// stamped with the need id and the guard's verdict while it waits, still claimed.
type OpenNeed struct {
	NeedID          string
	Kind            string
	Status          string
	EffectIndex     *int
	Question        string
	Fields          []byte
	ActionDigest    string
	ExpiresAt       *time.Time
	ProgressSummary string
	GuardVerdict    string
	GuardReason     string
	Event           OpEventWrite
	// KeepLease parks the operation without releasing its lease: the driver
	// holds its resources (a live browser session) and waits for the answer
	// itself, instead of ending the drive and being re-leased afterwards.
	KeepLease bool
	// Route, when set, routes the need instead of the mandate's routing: a
	// workspace rule names who answers it.
	Route *shadway.ApprovalRoute
	// Rule, when set, records the rule that raised the need; its resolution
	// is recorded when the need is answered or expires.
	Rule *RuleDecision
}

// OpenOperationNeed parks the operation on a new need under the fence. It rejects
// an illegal transition (only running may move to a waiting status) and, when the
// need gates an effect, links and guard-stamps that effect in the same write so a
// crash cannot leave a waiting operation with no record of what it waits on.
func (s *Store) OpenOperationNeed(ctx context.Context, id string, fence OpFence, n OpenNeed) (Operation, OperationNeed, error) {
	var (
		outOp   sqlcgen.Operation
		outNeed sqlcgen.OperationNeed
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		if !operationTransitionAllowed(cur.Status, n.Status) {
			return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, cur.Status, n.Status)
		}
		outNeed, err = q.CreateOperationNeed(ctx, sqlcgen.CreateOperationNeedParams{
			ID: n.NeedID, OperationID: id, Kind: n.Kind, EffectIndex: int32PtrFromInt(n.EffectIndex),
			Question: n.Question, Fields: jsonOrEmptyArray(n.Fields), ActionDigest: n.ActionDigest,
			ExpiresAt: n.ExpiresAt,
		})
		if err != nil {
			return fmt.Errorf("storage: create operation need %s: %w", id, err)
		}
		if n.Route != nil {
			outNeed, err = applyRoute(ctx, q, cur, outNeed, *n.Route)
		} else {
			outNeed, err = routeNeed(ctx, q, cur, outNeed)
		}
		if err != nil {
			return err
		}
		if n.Rule != nil {
			d := *n.Rule
			d.NeedID, d.OperationID = n.NeedID, id
			if n.EffectIndex != nil {
				idx := int32(*n.EffectIndex)
				d.EffectIndex = &idx
			}
			if cur.TaskID != nil {
				d.TaskID = *cur.TaskID
			}
			if err := recordRuleDecision(ctx, q, cur.OrgID, cur.Mode, d); err != nil {
				return err
			}
		}
		if n.EffectIndex != nil {
			if err := stampEffectNeed(ctx, q, id, *n.EffectIndex, n.NeedID, n.GuardVerdict, n.GuardReason); err != nil {
				return err
			}
		}
		adv := OpAdvance{Status: n.Status, ReleaseLease: !n.KeepLease, Events: eventsOf(n.Event)}
		if n.ProgressSummary != "" {
			adv.ProgressSummary = &n.ProgressSummary
		}
		outOp, err = q.UpdateOperation(ctx, advanceParams(cur, n.Status, adv))
		if err != nil {
			return fmt.Errorf("storage: park operation on need %s: %w", id, err)
		}
		if err := appendEvents(ctx, q, id, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		return s.appendNeedEvent(ctx, q, outOp, outNeed, outbox.TypeOperationNeedRaised, outNeed.RequestedAt)
	})
	if err != nil {
		return Operation{}, OperationNeed{}, err
	}
	return operationFromRow(outOp), operationNeedFromRow(outNeed), nil
}

// InvocationNeed opens a need without parking its operation. A live in-call action
// that needs approval or input raises one while the call stays running: the phone
// operation keeps driving the conversation, and the invocation alone waits. It
// carries no operation status change and touches no lease, so it is safe to open
// from the invocation runner, which holds the invocation's lease, not the op's.
type InvocationNeed struct {
	OperationID  string
	Kind         string
	EffectIndex  *int
	Question     string
	Fields       []byte
	ActionDigest string
	ExpiresAt    *time.Time
}

// RaiseInvocationNeed creates a non-parking need for a live invocation and returns
// it with its generated id. It returns ErrNeedPending when the operation already
// has a pending need, so the caller can tell the live agent to wait rather than
// racing two open asks against the one-pending index. The need_raised event is
// emitted in the same transaction, so the app learns of the ask atomically with it.
func (s *Store) RaiseInvocationNeed(ctx context.Context, n InvocationNeed) (OperationNeed, error) {
	var out sqlcgen.OperationNeed
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		op, err := q.GetOperation(ctx, n.OperationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: get operation %s: %w", n.OperationID, err)
		}
		out, err = q.CreateOperationNeed(ctx, sqlcgen.CreateOperationNeedParams{
			ID: ids.New("ned"), OperationID: n.OperationID, Kind: n.Kind,
			EffectIndex: int32PtrFromInt(n.EffectIndex), Question: n.Question,
			Fields: jsonOrEmptyArray(n.Fields), ActionDigest: n.ActionDigest, ExpiresAt: n.ExpiresAt,
		})
		if err != nil {
			return err
		}
		if out, err = routeNeed(ctx, q, op, out); err != nil {
			return err
		}
		return s.appendNeedEvent(ctx, q, op, out, outbox.TypeOperationNeedRaised, out.RequestedAt)
	})
	if isUniqueViolation(err, "operation_needs_one_pending_idx") {
		return OperationNeed{}, ErrNeedPending
	}
	if err != nil {
		return OperationNeed{}, fmt.Errorf("storage: raise invocation need %s: %w", n.OperationID, err)
	}
	return operationNeedFromRow(out), nil
}

// isUniqueViolation reports whether err is a Postgres unique-constraint violation on
// the named index. It lets a caller turn an expected collision (a second pending
// need) into a domain error instead of a raw driver failure.
func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

// AnswerNeed applies a decision to a pending need and resumes its operation. Approve
// authorizes the gated effect (its reservation stays); a denial moves the effect to
// denied and releases the reservation. InputCiphertext, when present, is the sealed
// one-shot the resuming driver reads once and deletes. The operation returns to
// running so the runner re-leases it and the driver acts on the settled effect.
type AnswerNeed struct {
	NeedID          string
	Approve         bool
	Decision        []byte
	InputCiphertext []byte
	ProgressSummary string
	Event           OpEventWrite
	At              time.Time
	// DecidedBy is who answered, for a rule's record of decisions.
	DecidedBy string
}

// AnswerOperationNeed resolves a pending need under the fence and moves the
// operation back to running. It returns ErrNeedNotPending when the need was already
// resolved, so a redelivered answer or an answer racing the expiry sweep no-ops
// rather than double-applying.
func (s *Store) AnswerOperationNeed(ctx context.Context, id string, fence OpFence, a AnswerNeed) (Operation, OperationNeed, error) {
	var (
		outOp   sqlcgen.Operation
		outNeed sqlcgen.OperationNeed
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, id, fence)
		if err != nil {
			return err
		}
		need, err := q.GetOperationNeedForUpdate(ctx, a.NeedID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock need %s: %w", a.NeedID, err)
		}
		if need.OperationID != id {
			return fmt.Errorf("storage: need %s does not belong to operation %s", a.NeedID, id)
		}
		if need.Status != NeedPending {
			return ErrNeedNotPending
		}
		outNeed, err = q.MarkOperationNeedAnswered(ctx, sqlcgen.MarkOperationNeedAnsweredParams{
			ID: a.NeedID, Decision: jsonOrEmptyObject(a.Decision), AnsweredAt: &a.At,
		})
		if err != nil {
			return fmt.Errorf("storage: answer need %s: %w", a.NeedID, err)
		}
		resolution := RuleDeclined
		if a.Approve {
			resolution = RuleApproved
		}
		if err := resolveRuleDecision(ctx, q, a.NeedID, resolution, a.DecidedBy, a.At); err != nil {
			return err
		}
		reserved := cur.SpendReservedMinor
		if need.EffectIndex != nil {
			reserved, err = settleGatedEffect(ctx, q, cur, int(*need.EffectIndex), a.Approve)
			if err != nil {
				return err
			}
		}
		if len(a.InputCiphertext) > 0 {
			if err := q.InsertOperationNeedInput(ctx, sqlcgen.InsertOperationNeedInputParams{
				NeedID: a.NeedID, Ciphertext: a.InputCiphertext,
			}); err != nil {
				return fmt.Errorf("storage: store need input %s: %w", a.NeedID, err)
			}
		}
		adv := OpAdvance{Status: OpRunning, Events: eventsOf(a.Event)}
		if a.ProgressSummary != "" {
			adv.ProgressSummary = &a.ProgressSummary
		}
		params := advanceParams(cur, OpRunning, adv)
		params.SpendReservedMinor = reserved
		outOp, err = q.UpdateOperation(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: resume operation on answer %s: %w", id, err)
		}
		if err := appendEvents(ctx, q, id, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		return s.appendNeedEvent(ctx, q, outOp, outNeed, outbox.TypeOperationNeedResolved, a.At)
	})
	if err != nil {
		return Operation{}, OperationNeed{}, err
	}
	return operationFromRow(outOp), operationNeedFromRow(outNeed), nil
}

// ExpireOperationNeed retires a pending need whose hold lapsed and wakes the parent
// blocked, denying the gated effect and releasing its reservation. It is unfenced:
// the runner's expiry sweep is a system action with no lease, and the operation row
// lock serializes it against a concurrent answer. A need already resolved returns
// the operation untouched. The operation returns to running so its driver can react
// to the denied effect (a phone driver speaks a scripted exit; others may re-ask).
func (s *Store) ExpireOperationNeed(ctx context.Context, needID string, now time.Time) (Operation, error) {
	var outOp sqlcgen.Operation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		need, err := q.GetOperationNeedForUpdate(ctx, needID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock need %s: %w", needID, err)
		}
		cur, err := q.GetOperationForUpdate(ctx, need.OperationID)
		if err != nil {
			return fmt.Errorf("storage: lock operation %s: %w", need.OperationID, err)
		}
		if need.Status != NeedPending {
			outOp = cur // already resolved; return the operation untouched
			return nil
		}
		expiredNeed, err := q.MarkOperationNeedExpired(ctx, sqlcgen.MarkOperationNeedExpiredParams{
			ID: needID, AnsweredAt: &now,
		})
		if err != nil {
			return fmt.Errorf("storage: expire need %s: %w", needID, err)
		}
		if err := resolveRuleDecision(ctx, q, needID, RuleExpired, "", now); err != nil {
			return err
		}
		reserved := cur.SpendReservedMinor
		if need.EffectIndex != nil {
			reserved, err = settleGatedEffect(ctx, q, cur, int(*need.EffectIndex), false)
			if err != nil {
				return err
			}
		}
		summary := "a required decision timed out"
		wake := OpEventWrite{
			Kind: "operation.blocked", ParentWake: true,
			Data: wakeBlockedData(cur.ID, needID, summary),
		}
		// Only running may leave a waiting status back to running; a need is only
		// ever opened from running, so the operation is in a waiting status here.
		if !operationTransitionAllowed(cur.Status, OpRunning) {
			return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, cur.Status, OpRunning)
		}
		adv := OpAdvance{Status: OpRunning, ProgressSummary: &summary, Events: []OpEventWrite{wake}}
		params := advanceParams(cur, OpRunning, adv)
		params.SpendReservedMinor = reserved
		outOp, err = q.UpdateOperation(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: resume operation on need expiry %s: %w", cur.ID, err)
		}
		if err := appendEvents(ctx, q, cur.ID, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		return s.appendNeedEvent(ctx, q, outOp, expiredNeed, outbox.TypeOperationNeedResolved, now)
	})
	if err != nil {
		return Operation{}, err
	}
	return operationFromRow(outOp), nil
}

// WithdrawOperationNeeds wakes a stopped operation that is parked on a need.
// A parked loop operation holds no lease, so nothing would see its cancel
// stamp until the need expired, and a paused browser run would sit on its
// question for up to a day after a person pressed Stop. Withdrawing the needs
// denies their gated effects and returns the operation to running, where its
// driver's next check sees the stamp and settles it canceled.
//
// It does nothing unless the cancel is stamped, the operation is waiting, and
// no driver holds its lease: a holder waiting in place polls the stamp itself.
// No parent wake is written; the canceled settle that follows carries one.
func (s *Store) WithdrawOperationNeeds(ctx context.Context, operationID string, now time.Time) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetOperationForUpdate(ctx, operationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock operation %s: %w", operationID, err)
		}
		waiting := cur.Status == OpWaitingInput || cur.Status == OpWaitingApproval
		leased := cur.LeaseExpiresAt != nil && cur.LeaseExpiresAt.After(now)
		if cur.CancelRequestedAt == nil || !waiting || leased {
			return nil
		}
		needs, err := q.ListPendingOperationNeeds(ctx, operationID)
		if err != nil {
			return fmt.Errorf("storage: list pending needs %s: %w", operationID, err)
		}
		reserved := cur.SpendReservedMinor
		withdrawn := make([]sqlcgen.OperationNeed, 0, len(needs))
		for _, n := range needs {
			row, err := q.MarkOperationNeedCanceled(ctx, sqlcgen.MarkOperationNeedCanceledParams{ID: n.ID, AnsweredAt: &now})
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("storage: withdraw need %s: %w", n.ID, err)
			}
			if err := resolveRuleDecision(ctx, q, n.ID, RuleExpired, "", now); err != nil {
				return err
			}
			if n.EffectIndex != nil {
				cur.SpendReservedMinor = reserved
				if reserved, err = settleGatedEffect(ctx, q, cur, int(*n.EffectIndex), false); err != nil {
					return err
				}
			}
			withdrawn = append(withdrawn, row)
		}
		summary := "stopped by request"
		params := advanceParams(cur, OpRunning, OpAdvance{Status: OpRunning, ProgressSummary: &summary})
		params.SpendReservedMinor = reserved
		out, err := q.UpdateOperation(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: resume stopped operation %s: %w", operationID, err)
		}
		for _, n := range withdrawn {
			if err := s.appendNeedEvent(ctx, q, out, n, outbox.TypeOperationNeedResolved, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetOperationNeed reads one need by id.
func (s *Store) GetOperationNeed(ctx context.Context, id string) (OperationNeed, error) {
	row, err := s.q.GetOperationNeed(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationNeed{}, ErrNotFound
	}
	if err != nil {
		return OperationNeed{}, fmt.Errorf("storage: get operation need %s: %w", id, err)
	}
	return operationNeedFromRow(row), nil
}

// ListPendingOperationNeeds returns an operation's pending needs (at most one), for
// the parent's operation snapshot.
func (s *Store) ListPendingOperationNeeds(ctx context.Context, operationID string) ([]OperationNeed, error) {
	rows, err := s.q.ListPendingOperationNeeds(ctx, operationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list pending needs %s: %w", operationID, err)
	}
	out := make([]OperationNeed, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationNeedFromRow(row))
	}
	return out, nil
}

// ListExpiredPendingNeeds returns pending needs past their deadline, for the
// runner's expiry sweep.
func (s *Store) ListExpiredPendingNeeds(ctx context.Context, now time.Time, limit int) ([]OperationNeed, error) {
	rows, err := s.q.ListExpiredPendingNeeds(ctx, sqlcgen.ListExpiredPendingNeedsParams{
		ExpiresAt: &now, Limit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list expired needs: %w", err)
	}
	out := make([]OperationNeed, 0, len(rows))
	for _, row := range rows {
		out = append(out, operationNeedFromRow(row))
	}
	return out, nil
}

// TakeOperationNeedInput reads and deletes the sealed one-shot answer in one
// transaction, so a secret the operation needed mid-flight is consumed exactly once
// and never lingers at rest. The bool is false when no input was stored.
func (s *Store) TakeOperationNeedInput(ctx context.Context, needID string) (orgID, mode string, ciphertext []byte, ok bool, err error) {
	txErr := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetOperationNeedInput(ctx, needID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // ok stays false
		}
		if err != nil {
			return fmt.Errorf("storage: read need input %s: %w", needID, err)
		}
		orgID, mode, ciphertext, ok = row.OrgID, row.Mode, row.Ciphertext, true
		if err := q.DeleteOperationNeedInput(ctx, needID); err != nil {
			return fmt.Errorf("storage: delete need input %s: %w", needID, err)
		}
		return nil
	})
	if txErr != nil {
		return "", "", nil, false, txErr
	}
	return orgID, mode, ciphertext, ok, nil
}

// HasOperationNeedInput reports whether a sealed one-shot answer is still present,
// for tests asserting delete-on-read.
func (s *Store) HasOperationNeedInput(ctx context.Context, needID string) (bool, error) {
	return s.q.HasOperationNeedInput(ctx, needID)
}

// ReadOperationNeedInput reads the sealed one-shot answer without deleting it, the
// first phase of a two-phase delivery: the caller opens and delivers the value, then
// calls DeleteOperationNeedInput only once delivery is confirmed, so a delivery that
// fails mid-flight can be retried rather than losing the value. The bool is false
// when no input was stored. It returns the tenant scope so the caller opens the
// ciphertext under the right purpose.
func (s *Store) ReadOperationNeedInput(ctx context.Context, needID string) (orgID, mode string, ciphertext []byte, ok bool, err error) {
	row, err := s.q.GetOperationNeedInput(ctx, needID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil, false, nil
	}
	if err != nil {
		return "", "", nil, false, fmt.Errorf("storage: read need input %s: %w", needID, err)
	}
	return row.OrgID, row.Mode, row.Ciphertext, true, nil
}

// DeleteOperationNeedInput consumes the sealed one-shot answer, the second phase of a
// two-phase delivery. It runs after delivery is confirmed, so the secret is gone once
// it has been used and never lingers at rest. Deleting an already-absent input is a
// no-op, so a redelivery that races the consume is harmless.
func (s *Store) DeleteOperationNeedInput(ctx context.Context, needID string) error {
	if err := s.q.DeleteOperationNeedInput(ctx, needID); err != nil {
		return fmt.Errorf("storage: delete need input %s: %w", needID, err)
	}
	return nil
}

// appendNeedEvent emits the outbox event for a need lifecycle change inside the
// caller's transaction, so the app learns of a need being raised or resolved in the
// same write that changed it. It no-ops when no projector is installed or the
// operation carries no mandate: the outbox is mandate-scoped, and an operation
// without one has no stream to emit onto. The dedupe key is the change identity, so
// a retried write appends the event once.
func (s *Store) appendNeedEvent(ctx context.Context, q *sqlcgen.Queries, op sqlcgen.Operation, need sqlcgen.OperationNeed, evType outbox.Type, at time.Time) error {
	if s.needEvents == nil || op.MandateID == nil || *op.MandateID == "" {
		return nil
	}
	projected := operationNeedFromRow(need)
	projected.MandateID = *op.MandateID
	data, err := s.needEvents(projected, op.Mode)
	if err != nil {
		return fmt.Errorf("storage: project need event %s: %w", need.ID, err)
	}
	if _, err := appendEvent(ctx, q, outbox.Event{
		OrgID: op.OrgID, Mode: op.Mode, MandateID: *op.MandateID, Type: evType,
		Data: data, OccurredAt: at, DedupeKey: string(evType) + ":" + need.ID,
	}); err != nil {
		return err
	}
	return nil
}

// settleGatedEffect authorizes or denies the effect a resolved need gated, under
// the operation lock the caller holds. Denial releases the effect's reservation and
// returns the reduced reserved total; authorization leaves the reservation for the
// dispatch that follows.
func settleGatedEffect(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.Operation, effectIndex int, approve bool) (int64, error) {
	eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{
		OperationID: cur.ID, EffectIndex: int32(effectIndex),
	})
	if err != nil {
		return cur.SpendReservedMinor, fmt.Errorf("storage: lock gated effect %s/%d: %w", cur.ID, effectIndex, err)
	}
	target := EffectDenied
	if approve {
		target = EffectAuthorized
	}
	if !effectTransitionAllowed(eff.Status, target) {
		return cur.SpendReservedMinor, fmt.Errorf("%w: effect %s -> %s", ErrIllegalTransition, eff.Status, target)
	}
	if _, err := q.UpdateOperationEffect(ctx, effectUpdateParams(eff, target, eff.Resolution, eff.DispatchingAt, eff.ResolvedAt)); err != nil {
		return cur.SpendReservedMinor, fmt.Errorf("storage: settle gated effect %s/%d: %w", cur.ID, effectIndex, err)
	}
	reserved := cur.SpendReservedMinor
	if !approve && eff.AmountMinor > 0 && cur.MandateID != nil {
		if err := q.ReleaseMandateSpend(ctx, sqlcgen.ReleaseMandateSpendParams{
			MandateID: *cur.MandateID, Amount: eff.AmountMinor,
		}); err != nil {
			return reserved, fmt.Errorf("storage: release denied effect spend %s: %w", cur.ID, err)
		}
		if err := settleOrgMonthSpend(ctx, q, cur, eff, false); err != nil {
			return reserved, err
		}
		reserved -= eff.AmountMinor
		if reserved < 0 {
			reserved = 0
		}
	}
	return reserved, nil
}

// stampEffectNeed links a claimed effect to the need gating it and records the
// guard's verdict on it while it waits.
func stampEffectNeed(ctx context.Context, q *sqlcgen.Queries, id string, effectIndex int, needID, verdict, reason string) error {
	eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{
		OperationID: id, EffectIndex: int32(effectIndex),
	})
	if err != nil {
		return fmt.Errorf("storage: lock effect for need %s/%d: %w", id, effectIndex, err)
	}
	params := effectUpdateParams(eff, eff.Status, eff.Resolution, eff.DispatchingAt, eff.ResolvedAt)
	params.NeedID = strPtr(needID)
	params.GuardVerdict = verdict
	params.GuardReason = reason
	if _, err := q.UpdateOperationEffect(ctx, params); err != nil {
		return fmt.Errorf("storage: link effect to need %s/%d: %w", id, effectIndex, err)
	}
	return nil
}

func operationNeedFromRow(row sqlcgen.OperationNeed) OperationNeed {
	return OperationNeed{
		ID: row.ID, OperationID: row.OperationID, Kind: row.Kind, Status: row.Status,
		EffectIndex: intPtrFromInt32(row.EffectIndex), Question: row.Question,
		Fields: row.Fields, ActionDigest: row.ActionDigest, Decision: row.Decision,
		RequestedAt: row.RequestedAt, ExpiresAt: row.ExpiresAt, AnsweredAt: row.AnsweredAt,
	}
}

func intPtrFromInt32(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func int32PtrFromInt(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(*p)
	return &v
}

func jsonOrEmptyArray(raw []byte) []byte {
	if len(raw) == 0 {
		return []byte("[]")
	}
	return raw
}

// wakeBlockedData is the secret-free payload a need-expiry parent wake carries: the
// operation, the need that lapsed, and a short summary. The delivery sweep turns it
// into the task signal payload.
func wakeBlockedData(operationID, needID, summary string) []byte {
	b, _ := json.Marshal(map[string]any{
		"operation": operationID,
		"kind":      "operation.blocked",
		"status":    OpRunning,
		"need":      needID,
		"summary":   summary,
	})
	return b
}
