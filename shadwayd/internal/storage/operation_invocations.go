package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Invocation statuses. queued and running are the work-queue states; waiting is
// parked on a need or a child operation; the rest are terminal.
const (
	InvocationQueued        = "queued"
	InvocationRunning       = "running"
	InvocationWaiting       = "waiting"
	InvocationCompleted     = "completed"
	InvocationFailed        = "failed"
	InvocationDenied        = "denied"
	InvocationCanceled      = "canceled"
	InvocationIndeterminate = "indeterminate"
)

// What a waiting invocation waits on.
const (
	InvocationWaitInput    = "input"
	InvocationWaitApproval = "approval"
	InvocationWaitChild    = "child"
)

// Continuation classes decide an invocation's fate when its driving session ends
// before it resolves. Live-only work exists only to continue the conversation and
// is canceled; post-call work is real-world action already in flight and finishes.
const (
	ContinuationLiveOnly   = "live_only"
	ContinuationPostCallOK = "post_call_ok"
)

// InvocationTerminal reports whether an invocation status is a resting state.
func InvocationTerminal(status string) bool {
	switch status {
	case InvocationCompleted, InvocationFailed, InvocationDenied,
		InvocationCanceled, InvocationIndeterminate:
		return true
	default:
		return false
	}
}

// OperationInvocation is one action a live operation invoked mid-flight, tracked
// as a durable work item. It links to the effect it authorized, the child
// operation it placed, and the need it is paused on.
type OperationInvocation struct {
	ID                 string
	OperationID        string
	OrgID              string
	Mode               string
	ProviderToolCallID string
	ActionName         string
	Params             []byte
	ParamsDigest       string
	Continuation       string
	Status             string
	WaitPhase          string
	EffectIndex        *int
	ChildOperationID   string
	NeedID             string
	Result             []byte
	ResultLabels       []byte
	ErrorCode          string
	Attempts           int
	LeaseToken         string
	LeaseExpiresAt     *time.Time
	NextAttemptAt      *time.Time
	CreatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
	DeliveredAt        *time.Time
	Use                []byte
	Released           []byte
	ReleaseReason      string
}

// NewInvocation is one invocation at claim time, keyed by its provider tool-call
// id within the operation. Continuation defaults to live_only when empty, the
// safe fate for work whose class the caller did not classify.
type NewInvocation struct {
	OperationID        string
	OrgID              string
	Mode               string
	ProviderToolCallID string
	ActionName         string
	Params             []byte
	ParamsDigest       string
	Continuation       string
	Use                []byte
}

// ClaimOperationInvocation inserts the invocation when its (operation, tool-call)
// pair is absent and returns the surviving row either way, plus whether this call
// inserted it. A redelivered tool call returns the recorded row so the caller can
// compare params_digest and answer identically; a mismatch is the caller's
// integrity failure to raise.
func (s *Store) ClaimOperationInvocation(ctx context.Context, n NewInvocation) (OperationInvocation, bool, error) {
	continuation := n.Continuation
	if continuation == "" {
		continuation = ContinuationLiveOnly
	}
	row, err := s.q.ClaimOperationInvocation(ctx, sqlcgen.ClaimOperationInvocationParams{
		ID: ids.New("inv"), OperationID: n.OperationID, OrgID: n.OrgID, Mode: n.Mode,
		ProviderToolCallID: n.ProviderToolCallID, ActionName: n.ActionName,
		Params: jsonOrEmptyObject(n.Params), ParamsDigest: n.ParamsDigest, Continuation: continuation,
		Use: n.Use,
	})
	if err != nil {
		return OperationInvocation{}, false, fmt.Errorf("storage: claim invocation %s/%s: %w",
			n.OperationID, n.ProviderToolCallID, err)
	}
	return operationInvocationFromClaim(row), row.Inserted, nil
}

// GetOperationInvocation reads one invocation by id.
func (s *Store) GetOperationInvocation(ctx context.Context, id string) (OperationInvocation, error) {
	row, err := s.q.GetOperationInvocation(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: get invocation %s: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// GetOperationInvocationByToolCall resolves a provider tool-call id within an
// operation back to its invocation, for the dedupe check.
func (s *Store) GetOperationInvocationByToolCall(ctx context.Context, operationID, toolCallID string) (OperationInvocation, error) {
	row, err := s.q.GetOperationInvocationByToolCall(ctx, sqlcgen.GetOperationInvocationByToolCallParams{
		OperationID: operationID, ProviderToolCallID: toolCallID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: get invocation %s/%s: %w", operationID, toolCallID, err)
	}
	return operationInvocationFromRow(row), nil
}

// GetOperationInvocationByChild resolves a child operation back to the invocation
// that placed it, for folding a child's terminal wake into its invocation.
func (s *Store) GetOperationInvocationByChild(ctx context.Context, childOperationID string) (OperationInvocation, error) {
	row, err := s.q.GetOperationInvocationByChild(ctx, strPtr(childOperationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: get invocation by child %s: %w", childOperationID, err)
	}
	return operationInvocationFromRow(row), nil
}

// GetOperationInvocationByNeed resolves an answered need back to the invocation
// parked on it, so a resolved approval or input resumes the exact invocation.
func (s *Store) GetOperationInvocationByNeed(ctx context.Context, needID string) (OperationInvocation, error) {
	row, err := s.q.GetOperationInvocationByNeed(ctx, strPtr(needID))
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: get invocation by need %s: %w", needID, err)
	}
	return operationInvocationFromRow(row), nil
}

// LeaseOperationInvocations claims a batch of runnable invocations for one worker,
// moving each to running under the lease. Fresh queued items whose retry clock is
// due and running items whose lease lapsed are both claimed.
func (s *Store) LeaseOperationInvocations(ctx context.Context, token string, until, now time.Time, limit int) ([]OperationInvocation, error) {
	rows, err := s.q.LeaseOperationInvocations(ctx, sqlcgen.LeaseOperationInvocationsParams{
		LeaseToken: token, LeaseUntil: &until, Now: &now, BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: lease invocations: %w", err)
	}
	out := make([]OperationInvocation, len(rows))
	for i, row := range rows {
		out[i] = operationInvocationFromRow(row)
	}
	return out, nil
}

// RenewOperationInvocationLease extends a running lease without counting an
// attempt. It returns ErrLeaseLost when the token no longer owns the row.
func (s *Store) RenewOperationInvocationLease(ctx context.Context, id, token string, until time.Time) error {
	affected, err := s.q.RenewOperationInvocationLease(ctx, sqlcgen.RenewOperationInvocationLeaseParams{
		ID: id, LeaseToken: token, LeaseUntil: &until,
	})
	if err != nil {
		return fmt.Errorf("storage: renew invocation lease %s: %w", id, err)
	}
	if affected == 0 {
		return ErrLeaseLost
	}
	return nil
}

// InvocationResult is a completed inline action's outcome: the result the projector
// gates into the live session, its output labels, and the effect it authorized.
type InvocationResult struct {
	ID           string
	LeaseToken   string
	Result       []byte
	ResultLabels []byte
	EffectIndex  *int
	At           time.Time
}

// CompleteOperationInvocation records a finished inline action. Only a running
// invocation this worker still leases advances; a lost lease returns ErrLeaseLost.
func (s *Store) CompleteOperationInvocation(ctx context.Context, r InvocationResult) (OperationInvocation, error) {
	row, err := s.q.CompleteOperationInvocation(ctx, sqlcgen.CompleteOperationInvocationParams{
		ID: r.ID, LeaseToken: r.LeaseToken, Result: r.Result, ResultLabels: r.ResultLabels,
		EffectIndex: int32PtrFromInt(r.EffectIndex), Now: &r.At,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrLeaseLost
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: complete invocation %s: %w", r.ID, err)
	}
	return operationInvocationFromRow(row), nil
}

// InvocationWait parks an invocation on a need or a child operation while the
// driving session stays live. Exactly one of NeedID / ChildOperationID is set,
// matching Phase.
type InvocationWait struct {
	ID               string
	LeaseToken       string
	Phase            string
	EffectIndex      *int
	NeedID           string
	ChildOperationID string
}

// WaitOperationInvocation parks a running invocation. A lost lease returns
// ErrLeaseLost.
func (s *Store) WaitOperationInvocation(ctx context.Context, w InvocationWait) (OperationInvocation, error) {
	row, err := s.q.WaitOperationInvocation(ctx, sqlcgen.WaitOperationInvocationParams{
		ID: w.ID, LeaseToken: w.LeaseToken, WaitPhase: w.Phase, EffectIndex: int32PtrFromInt(w.EffectIndex),
		NeedID: strPtrOrNil(w.NeedID), ChildOperationID: strPtrOrNil(w.ChildOperationID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrLeaseLost
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: wait invocation %s: %w", w.ID, err)
	}
	return operationInvocationFromRow(row), nil
}

// ResumeOperationInvocation returns a waiting invocation to the queue so the runner
// re-leases it, after its need was answered or its child settled.
func (s *Store) ResumeOperationInvocation(ctx context.Context, id string) (OperationInvocation, error) {
	row, err := s.q.ResumeOperationInvocation(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: resume invocation %s: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// RescheduleOperationInvocation returns a running invocation to the queue for a
// later retry after a transient failure. A lost lease returns ErrLeaseLost.
func (s *Store) RescheduleOperationInvocation(ctx context.Context, id, token, errorCode string, nextAttemptAt time.Time) (OperationInvocation, error) {
	row, err := s.q.RescheduleOperationInvocation(ctx, sqlcgen.RescheduleOperationInvocationParams{
		ID: id, LeaseToken: token, ErrorCode: errorCode, NextAttemptAt: &nextAttemptAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrLeaseLost
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: reschedule invocation %s: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// FailOperationInvocation records a terminal failure with its code. status is
// 'denied' for a guard denial, otherwise 'failed', 'canceled', or 'indeterminate'.
func (s *Store) FailOperationInvocation(ctx context.Context, id, status, errorCode string, at time.Time) (OperationInvocation, error) {
	if !InvocationTerminal(status) {
		return OperationInvocation{}, fmt.Errorf("storage: fail invocation %s: %q is not terminal", id, status)
	}
	row, err := s.q.FailOperationInvocation(ctx, sqlcgen.FailOperationInvocationParams{
		ID: id, Status: status, ErrorCode: errorCode, Now: &at,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: fail invocation %s: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// SettleOperationInvocationFailed records a terminal failure under the lease the
// runner holds. status is 'denied' for a guard denial, otherwise 'failed',
// 'canceled', or 'indeterminate'. A lost lease returns ErrLeaseLost, so a worker
// whose lease was taken over cannot settle an invocation the new owner runs.
func (s *Store) SettleOperationInvocationFailed(ctx context.Context, id, token, status, errorCode string, at time.Time) (OperationInvocation, error) {
	if !InvocationTerminal(status) {
		return OperationInvocation{}, fmt.Errorf("storage: settle invocation %s failed: %q is not terminal", id, status)
	}
	row, err := s.q.SettleOperationInvocationFailed(ctx, sqlcgen.SettleOperationInvocationFailedParams{
		ID: id, LeaseToken: token, Status: status, ErrorCode: errorCode, Now: &at,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrLeaseLost
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: settle invocation %s failed: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// SetOperationInvocationChild links an invocation to the child operation it placed.
func (s *Store) SetOperationInvocationChild(ctx context.Context, id, childOperationID string) error {
	if err := s.q.SetOperationInvocationChild(ctx, sqlcgen.SetOperationInvocationChildParams{
		ID: id, ChildOperationID: strPtr(childOperationID),
	}); err != nil {
		return fmt.Errorf("storage: set invocation child %s: %w", id, err)
	}
	return nil
}

// WaitInvocationOnChild parks a running invocation on the child operation it placed
// and reclassifies it post-call-ok, so the started work outlives the call. A lost
// lease returns ErrLeaseLost.
func (s *Store) WaitInvocationOnChild(ctx context.Context, id, token, childOperationID string) (OperationInvocation, error) {
	row, err := s.q.WaitInvocationOnChild(ctx, sqlcgen.WaitInvocationOnChildParams{
		ID: id, LeaseToken: token, ChildOperationID: strPtr(childOperationID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrLeaseLost
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: wait invocation on child %s: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// SettleInvocationFromChild folds a settled child operation's outcome into the
// invocation waiting on it, unfenced (a waiting invocation holds no lease). It
// matches only an invocation still waiting on a child, so a redelivered child wake
// returns ErrNotFound, which the caller treats as an already-folded no-op.
func (s *Store) SettleInvocationFromChild(ctx context.Context, id, status, errorCode string, result, labels []byte, at time.Time) (OperationInvocation, error) {
	if !InvocationTerminal(status) {
		return OperationInvocation{}, fmt.Errorf("storage: settle invocation %s from child: %q is not terminal", id, status)
	}
	row, err := s.q.SettleInvocationFromChild(ctx, sqlcgen.SettleInvocationFromChildParams{
		ID: id, Status: status, Result: result, ResultLabels: labels, ErrorCode: errorCode, Now: &at,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, ErrNotFound
	}
	if err != nil {
		return OperationInvocation{}, fmt.Errorf("storage: settle invocation %s from child: %w", id, err)
	}
	return operationInvocationFromRow(row), nil
}

// CancelLiveOnlyInvocations cancels an operation's open live-only invocations when
// its session ends, returning the child operation ids among them so the caller can
// cascade the cancel. Post-call-ok work is left untouched to finish.
func (s *Store) CancelLiveOnlyInvocations(ctx context.Context, operationID, errorCode string, at time.Time) ([]string, error) {
	rows, err := s.q.CancelOpenOperationInvocations(ctx, sqlcgen.CancelOpenOperationInvocationsParams{
		OperationID: operationID, Continuation: ContinuationLiveOnly, ErrorCode: errorCode, Now: &at,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: cancel live-only invocations %s: %w", operationID, err)
	}
	var children []string
	for _, child := range rows {
		if child != nil && *child != "" {
			children = append(children, *child)
		}
	}
	return children, nil
}

// CountOpenChildInvocations counts an operation's open post-call-ok invocations, for
// the per-operation child fan-out cap and the call-ended decision to keep the parent
// open until its children resolve.
func (s *Store) CountOpenChildInvocations(ctx context.Context, operationID string) (int, error) {
	n, err := s.q.CountOpenChildInvocations(ctx, operationID)
	if err != nil {
		return 0, fmt.Errorf("storage: count open child invocations %s: %w", operationID, err)
	}
	return int(n), nil
}

// ListOpenOperationInvocations returns an operation's unfinished invocations, for
// the in-flight cap and for deciding what to cancel when a session ends.
func (s *Store) ListOpenOperationInvocations(ctx context.Context, operationID string) ([]OperationInvocation, error) {
	rows, err := s.q.ListOpenOperationInvocations(ctx, operationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list open invocations %s: %w", operationID, err)
	}
	out := make([]OperationInvocation, len(rows))
	for i, row := range rows {
		out[i] = operationInvocationFromRow(row)
	}
	return out, nil
}

// ListOperationInvocations pages all of one operation's invocations newest first,
// over a stable (created_at, id) keyset. The caller scopes the parent operation to
// the tenant before this runs. It fetches one row past limit so the caller can
// tell whether another page follows.
func (s *Store) ListOperationInvocations(ctx context.Context, operationID string, limit int32, afterCreated *time.Time, afterID *string) ([]OperationInvocation, error) {
	rows, err := s.q.ListOperationInvocations(ctx, sqlcgen.ListOperationInvocationsParams{
		OperationID: operationID, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list invocations %s: %w", operationID, err)
	}
	out := make([]OperationInvocation, len(rows))
	for i, row := range rows {
		out[i] = operationInvocationFromRow(row)
	}
	return out, nil
}

// CountOpenOperationInvocations counts an operation's unfinished invocations.
func (s *Store) CountOpenOperationInvocations(ctx context.Context, operationID string) (int, error) {
	n, err := s.q.CountOpenOperationInvocations(ctx, operationID)
	if err != nil {
		return 0, fmt.Errorf("storage: count open invocations %s: %w", operationID, err)
	}
	return int(n), nil
}

// ClaimInvocationDelivery is the write-once claim that decides which path delivers a
// terminal invocation's result to the live call. It returns the row and true when
// this call set delivered_at, and false (with no error) when delivery was already
// claimed, so the caller stands down rather than deliver a second time.
func (s *Store) ClaimInvocationDelivery(ctx context.Context, id string, at time.Time) (OperationInvocation, bool, error) {
	row, err := s.q.ClaimInvocationDelivery(ctx, sqlcgen.ClaimInvocationDeliveryParams{ID: id, DeliveredAt: &at})
	if errors.Is(err, pgx.ErrNoRows) {
		return OperationInvocation{}, false, nil
	}
	if err != nil {
		return OperationInvocation{}, false, fmt.Errorf("storage: claim invocation delivery %s: %w", id, err)
	}
	return operationInvocationFromRow(row), true, nil
}

// ReleaseInvocationDelivery gives up the delivery claim made at `at` after the push
// into the live call failed, so the result is delivered on a retry rather than lost.
func (s *Store) ReleaseInvocationDelivery(ctx context.Context, id string, at time.Time) error {
	if err := s.q.ReleaseInvocationDelivery(ctx, sqlcgen.ReleaseInvocationDeliveryParams{ID: id, DeliveredAt: &at}); err != nil {
		return fmt.Errorf("storage: release invocation delivery %s: %w", id, err)
	}
	return nil
}

// ListTerminalUndeliveredInvocations returns terminal invocations whose delivery was
// never claimed, oldest first, for the recovery scan that re-enqueues a delivery a
// crash dropped between settling the invocation and enqueuing its delivery command.
func (s *Store) ListTerminalUndeliveredInvocations(ctx context.Context, limit int) ([]OperationInvocation, error) {
	rows, err := s.q.ListTerminalUndeliveredInvocations(ctx, int32(limit))
	if err != nil {
		return nil, fmt.Errorf("storage: list undelivered invocations: %w", err)
	}
	out := make([]OperationInvocation, len(rows))
	for i, row := range rows {
		out[i] = operationInvocationFromRow(row)
	}
	return out, nil
}

// SetInvocationReleased records the declassified fact a delivery path cleared for the
// live call, or null with a reason when it blocked, so a redelivery answers the same
// way instead of deriving the fact again.
func (s *Store) SetInvocationReleased(ctx context.Context, id string, released []byte, reason string) error {
	if err := s.q.SetInvocationReleased(ctx, sqlcgen.SetInvocationReleasedParams{
		ID: id, Released: released, ReleaseReason: strPtrOrNil(reason),
	}); err != nil {
		return fmt.Errorf("storage: set invocation released %s: %w", id, err)
	}
	return nil
}

// ReleaseDecisionRecord is one declassification decision for the audit trail: what
// crossed a confidentiality boundary, to which sink, derived how, and why.
type ReleaseDecisionRecord struct {
	OrgID        string
	TaskID       string
	OperationID  string
	InvocationID string
	Capability   string
	Sink         string
	Destination  string
	Purpose      string
	Question     string
	Expect       string
	SourceLabels []byte
	Outcome      string
	Tier         string
	Reason       string
	Fact         []byte
}

// RecordReleaseDecision appends one declassification decision to the audit trail.
func (s *Store) RecordReleaseDecision(ctx context.Context, r ReleaseDecisionRecord) error {
	if err := s.q.RecordReleaseDecision(ctx, sqlcgen.RecordReleaseDecisionParams{
		ID: ids.New("rel"), OrgID: r.OrgID, TaskID: strPtrOrNil(r.TaskID),
		OperationID: strPtrOrNil(r.OperationID), InvocationID: strPtrOrNil(r.InvocationID),
		Capability: strPtrOrNil(r.Capability), Sink: r.Sink, Destination: strPtrOrNil(r.Destination),
		Purpose: strPtrOrNil(r.Purpose), Question: strPtrOrNil(r.Question), Expect: strPtrOrNil(r.Expect),
		SourceLabels: r.SourceLabels, Outcome: r.Outcome, Tier: strPtrOrNil(r.Tier),
		Reason: strPtrOrNil(r.Reason), Fact: r.Fact,
	}); err != nil {
		return fmt.Errorf("storage: record release decision for %s: %w", r.InvocationID, err)
	}
	return nil
}

// strPtrOrNil returns nil for an empty string so an unset foreign key stays null
// rather than referencing an empty id.
func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func operationInvocationFromRow(row sqlcgen.OperationInvocation) OperationInvocation {
	return OperationInvocation{
		ID: row.ID, OperationID: row.OperationID, OrgID: row.OrgID, Mode: row.Mode,
		ProviderToolCallID: row.ProviderToolCallID, ActionName: row.ActionName,
		Params: row.Params, ParamsDigest: row.ParamsDigest, Continuation: row.Continuation,
		Status: row.Status, WaitPhase: row.WaitPhase, EffectIndex: intPtrFromInt32(row.EffectIndex),
		ChildOperationID: derefStr(row.ChildOperationID), NeedID: derefStr(row.NeedID),
		Result: row.Result, ResultLabels: row.ResultLabels, ErrorCode: row.ErrorCode,
		Attempts: int(row.Attempts), LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		NextAttemptAt: row.NextAttemptAt, CreatedAt: row.CreatedAt,
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt, DeliveredAt: row.DeliveredAt,
		Use: row.Use, Released: row.Released, ReleaseReason: derefStr(row.ReleaseReason),
	}
}

// operationInvocationFromClaim maps the claim row, which is the invocation model
// plus the inserted flag, to the domain type.
func operationInvocationFromClaim(row sqlcgen.ClaimOperationInvocationRow) OperationInvocation {
	return OperationInvocation{
		ID: row.ID, OperationID: row.OperationID, OrgID: row.OrgID, Mode: row.Mode,
		ProviderToolCallID: row.ProviderToolCallID, ActionName: row.ActionName,
		Params: row.Params, ParamsDigest: row.ParamsDigest, Continuation: row.Continuation,
		Status: row.Status, WaitPhase: row.WaitPhase, EffectIndex: intPtrFromInt32(row.EffectIndex),
		ChildOperationID: derefStr(row.ChildOperationID), NeedID: derefStr(row.NeedID),
		Result: row.Result, ResultLabels: row.ResultLabels, ErrorCode: row.ErrorCode,
		Attempts: int(row.Attempts), LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		NextAttemptAt: row.NextAttemptAt, CreatedAt: row.CreatedAt,
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt, DeliveredAt: row.DeliveredAt,
		Use: row.Use, Released: row.Released, ReleaseReason: derefStr(row.ReleaseReason),
	}
}
