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

// Phone-call statuses, a normalized transport lifecycle. attempting is written
// before the single POST; registered means Retell accepted the create; ongoing
// means connected; the rest are terminal. A create that never connects settles
// not_connected, never ongoing. Transitions are monotonic: a delayed duplicate
// event can never regress a call that already reached a later state.
const (
	CallAttempting   = "attempting"
	CallRegistered   = "registered"
	CallOngoing      = "ongoing"
	CallEnded        = "ended"
	CallNotConnected = "not_connected"
	CallError        = "error"
	CallRejected     = "rejected"
)

// phoneCallRank orders the call lifecycle so a promotion only ever advances. The
// four terminal states share the top rank: whichever lands first wins, and none
// can be overwritten by a later, out-of-order event.
func phoneCallRank(status string) int {
	switch status {
	case CallAttempting:
		return 0
	case CallRegistered:
		return 1
	case CallOngoing:
		return 2
	case CallEnded, CallNotConnected, CallError, CallRejected:
		return 3
	default:
		return -1
	}
}

// PhoneCall is one call record: an outbound attempt keyed by the loop's operation
// id, or an inbound call keyed "inbound:<call_id>". agent_id and phone_number_id
// are historical snapshots that survive later reassignment.
type PhoneCall struct {
	OperationID     string
	OrgID           string
	Mode            string
	TaskID          string
	AgentID         string
	PhoneNumberID   string
	Ref             string
	Action          string
	Direction       string
	Status          string
	ErrorCode       string
	ProviderCallID  string
	RootOperationID string
	FromNumber      string
	ToNumber        string
	RequestHash     string
	AttemptedAt     time.Time
	UpdatedAt       time.Time
}

// NewPhoneCall is the call record captured at claim time, before the single POST.
// Objective, Prohibitions, and MaxSpendMinor seed the operation the dual-write
// claim opens; they are ignored by the legacy single-write ClaimPhoneCall.
type NewPhoneCall struct {
	OperationID   string
	OrgID         string
	Mode          string
	TaskID        string
	AgentID       string
	PhoneNumberID string
	Ref           string
	Action        string
	Direction     string
	FromNumber    string
	ToNumber      string
	RequestHash   string
	Objective     string
	Prohibitions  []string
	MaxSpendMinor int64
	// ParentOperationID and OriginInvocationID link a call placed as a child of a
	// live operation back to its parent and the invocation that placed it. Empty for
	// a top-level call; ignored by the legacy single-write ClaimPhoneCall.
	ParentOperationID  string
	OriginInvocationID string
	// Sensitive marks a call that carries a protected value from the start, so
	// its recording and transcript are never kept.
	Sensitive bool
}

// ClaimPhoneCall inserts the call record when its operation id is absent and
// returns the surviving row either way, plus whether this call inserted it. The
// caller whose insert took the row owns the single POST; a replay gets the
// original record back and dispatches nothing.
func (s *Store) ClaimPhoneCall(ctx context.Context, n NewPhoneCall) (PhoneCall, bool, error) {
	direction := n.Direction
	if direction == "" {
		direction = "outbound"
	}
	row, err := s.q.ClaimPhoneCall(ctx, sqlcgen.ClaimPhoneCallParams{
		OperationID: n.OperationID, OrgID: n.OrgID, Mode: n.Mode,
		TaskID: strPtr(n.TaskID), AgentID: strPtr(n.AgentID), PhoneNumberID: strPtr(n.PhoneNumberID),
		Ref: n.Ref, Action: n.Action, Direction: direction,
		FromNumber: n.FromNumber, ToNumber: n.ToNumber, RequestHash: n.RequestHash, Sensitive: n.Sensitive,
	})
	if err != nil {
		return PhoneCall{}, false, fmt.Errorf("storage: claim phone call %s: %w", n.OperationID, err)
	}
	return phoneCallFromClaimRow(row), row.Inserted, nil
}

// ClaimPhoneCallWithOperation places a phone call and its owning operation row in
// one transaction, linked by root_operation_id, so the parent waits on the
// operation and the ingress tap folds the call's webhooks into it. Both rows key
// off the same execution key (the call's operation_id), so a placement replay
// returns the originals and moves no counter. The operation is event-mode and
// starts queued; its first webhook (call_started) drives it to running. bounds is
// the operation's runtime bounds snapshot; maxOpenPerMandate <= 0 is uncapped.
// The returned bool is true only for the caller whose insert placed the call.
func (s *Store) ClaimPhoneCallWithOperation(ctx context.Context, n NewPhoneCall, mandateID string, bounds []byte, maxOpenPerMandate int) (PhoneCall, Operation, bool, error) {
	direction := n.Direction
	if direction == "" {
		direction = "outbound"
	}
	prohibitions, err := marshalStrings(n.Prohibitions)
	if err != nil {
		return PhoneCall{}, Operation{}, false, fmt.Errorf("storage: claim phone call+op %s: %w", n.OperationID, err)
	}
	if len(bounds) == 0 {
		bounds = []byte("{}")
	}
	cap32 := int32(math.MaxInt32)
	if maxOpenPerMandate > 0 {
		cap32 = int32(maxOpenPerMandate)
	}

	var (
		opRow  sqlcgen.Operation
		pcRow  sqlcgen.PhoneCall
		placed bool
	)
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		claimed, err := q.ClaimOperation(ctx, sqlcgen.ClaimOperationParams{
			ID: ids.New("op"), ExecutionKey: n.OperationID, OrgID: n.OrgID, Mode: n.Mode,
			TaskID: strPtr(n.TaskID), MandateID: strPtr(mandateID), AgentID: strPtr(n.AgentID),
			Kind: "phone.call", RunMode: RunModeEvent, Status: OpQueued, Objective: n.Objective,
			Prohibitions: prohibitions, MaxSpendMinor: n.MaxSpendMinor, Bounds: bounds,
			RequestHash:       n.RequestHash,
			ParentOperationID: strPtrOrNil(n.ParentOperationID), OriginInvocationID: strPtrOrNil(n.OriginInvocationID),
		})
		if err != nil {
			return fmt.Errorf("storage: claim operation for call %s: %w", n.OperationID, err)
		}
		placed = claimed.Inserted
		opRow = operationBaseFromClaim(claimed)
		if placed && mandateID != "" {
			if err := q.SeedMandateUsage(ctx, mandateID); err != nil {
				return fmt.Errorf("storage: seed mandate usage %s: %w", mandateID, err)
			}
			affected, err := q.IncrementOpenOperations(ctx, sqlcgen.IncrementOpenOperationsParams{MandateID: mandateID, Cap: cap32})
			if err != nil {
				return fmt.Errorf("storage: raise open operations %s: %w", mandateID, err)
			}
			if affected == 0 {
				return ErrOperationLimit
			}
		}

		row, err := q.ClaimPhoneCall(ctx, sqlcgen.ClaimPhoneCallParams{
			OperationID: n.OperationID, OrgID: n.OrgID, Mode: n.Mode,
			TaskID: strPtr(n.TaskID), AgentID: strPtr(n.AgentID), PhoneNumberID: strPtr(n.PhoneNumberID),
			Ref: n.Ref, Action: n.Action, Direction: direction,
			FromNumber: n.FromNumber, ToNumber: n.ToNumber, RequestHash: n.RequestHash, Sensitive: n.Sensitive,
		})
		if err != nil {
			return fmt.Errorf("storage: claim phone call %s: %w", n.OperationID, err)
		}
		pcRow = phoneCallRowBase(row)
		if placed {
			if err := q.SetPhoneCallRootOperation(ctx, sqlcgen.SetPhoneCallRootOperationParams{
				OperationID: n.OperationID, RootOperationID: strPtr(opRow.ID), MandateID: strPtrOrNil(mandateID),
			}); err != nil {
				return fmt.Errorf("storage: link phone call to operation %s: %w", n.OperationID, err)
			}
			pcRow.RootOperationID = strPtr(opRow.ID)
		}
		return nil
	})
	if err != nil {
		return PhoneCall{}, Operation{}, false, err
	}
	return phoneCallFromRow(pcRow), operationFromRow(opRow), placed, nil
}

// GetPhoneCall reads one call record by its operation id.
func (s *Store) GetPhoneCall(ctx context.Context, operationID string) (PhoneCall, error) {
	row, err := s.q.GetPhoneCall(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneCall{}, ErrNotFound
	}
	if err != nil {
		return PhoneCall{}, fmt.Errorf("storage: get phone call %s: %w", operationID, err)
	}
	return phoneCallFromRow(row), nil
}

// GetPhoneCallByProviderID resolves a Retell call id to its record — the outbound
// event correlator and the get_call ownership check both read it.
func (s *Store) GetPhoneCallByProviderID(ctx context.Context, providerCallID string) (PhoneCall, error) {
	row, err := s.q.GetPhoneCallByProviderID(ctx, providerCallID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneCall{}, ErrNotFound
	}
	if err != nil {
		return PhoneCall{}, fmt.Errorf("storage: get phone call by provider id %s: %w", providerCallID, err)
	}
	return phoneCallFromRow(row), nil
}

// PhoneCallUpdate is the mutable outcome written on a lifecycle event. Status only
// ever advances (monotonic rank); ProviderCallID is adopted the first time it is
// known and never overwritten thereafter; a non-empty ErrorCode is recorded.
type PhoneCallUpdate struct {
	Status         string
	ErrorCode      string
	ProviderCallID string
}

// AdvancePhoneCall applies an outcome under a row lock, enforcing monotonicity: a
// status that does not advance past the current one leaves the status untouched,
// so an out-of-order or duplicate event cannot regress the record. The provider
// call id is adopted only when currently empty.
func (s *Store) AdvancePhoneCall(ctx context.Context, operationID string, u PhoneCallUpdate) (PhoneCall, error) {
	var out sqlcgen.PhoneCall
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetPhoneCallForUpdate(ctx, operationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock phone call %s: %w", operationID, err)
		}
		status := cur.Status
		if u.Status != "" && phoneCallRank(u.Status) > phoneCallRank(cur.Status) {
			status = u.Status
		}
		errorCode := cur.ErrorCode
		if u.ErrorCode != "" {
			errorCode = u.ErrorCode
		}
		providerCallID := cur.ProviderCallID
		if providerCallID == "" && u.ProviderCallID != "" {
			providerCallID = u.ProviderCallID
		}
		out, err = q.UpdatePhoneCall(ctx, sqlcgen.UpdatePhoneCallParams{
			OperationID: operationID, Status: status, ErrorCode: errorCode, ProviderCallID: providerCallID,
		})
		if err != nil {
			return fmt.Errorf("storage: update phone call %s: %w", operationID, err)
		}
		return nil
	})
	if err != nil {
		return PhoneCall{}, err
	}
	return phoneCallFromRow(out), nil
}

func phoneCallFromRow(row sqlcgen.PhoneCall) PhoneCall {
	return PhoneCall{
		OperationID: row.OperationID, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), AgentID: derefStr(row.AgentID), PhoneNumberID: derefStr(row.PhoneNumberID),
		Ref: row.Ref, Action: row.Action, Direction: row.Direction, Status: row.Status,
		ErrorCode: row.ErrorCode, ProviderCallID: row.ProviderCallID, RootOperationID: derefStr(row.RootOperationID),
		FromNumber: row.FromNumber, ToNumber: row.ToNumber, RequestHash: row.RequestHash,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
}

func phoneCallFromClaimRow(row sqlcgen.ClaimPhoneCallRow) PhoneCall {
	return phoneCallFromRow(phoneCallRowBase(row))
}

// phoneCallRowBase strips ClaimPhoneCallRow's trailing inserted flag so one mapper
// serves every query shape.
func phoneCallRowBase(row sqlcgen.ClaimPhoneCallRow) sqlcgen.PhoneCall {
	return sqlcgen.PhoneCall{
		OperationID: row.OperationID, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: row.TaskID, AgentID: row.AgentID, PhoneNumberID: row.PhoneNumberID,
		Ref: row.Ref, Action: row.Action, Direction: row.Direction, Status: row.Status,
		ErrorCode: row.ErrorCode, ProviderCallID: row.ProviderCallID, RootOperationID: row.RootOperationID,
		FromNumber: row.FromNumber, ToNumber: row.ToNumber, RequestHash: row.RequestHash,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
}
