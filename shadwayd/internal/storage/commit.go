package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// CommitClaim records one commitment effect a mid-call function gate decided, keyed
// by the Retell tool-call id so a redelivered webhook does not gate twice. Status is
// the guard's ruling projected onto the effect graph (authorized, claimed while a
// need is pending, or denied). Reserve holds mandate spend for an allow or a pending
// approval; a denial reserves nothing. Need, when set, opens the commitment need the
// pending verdict waits on while the call stays live (the operation is not parked).
type CommitClaim struct {
	Kind             string
	Params           []byte
	Consequence      []byte
	AmountMinor      int64
	Status           string
	GuardVerdict     string
	GuardReason      string
	AuthorityVersion string
	IdempotencyKey   string
	Reserve          bool
	Need             *CommitNeed
	Event            OpEventWrite
}

// CommitNeed is the pending commitment ask created alongside a paused commit effect.
// The operation keeps running (the call is live); only the effect waits.
type CommitNeed struct {
	NeedID       string
	ActionDigest string
	Question     string
	ExpiresAt    *time.Time
}

// RecordCommitEffect records a commitment effect under the fence, deduped by its
// tool-call id. The bool reports whether this call recorded the effect (true) or
// found one a prior delivery already recorded (false), so the handler returns the
// same verdict on a redelivery. When the guard cleared a spend-bearing commitment
// the mandate cannot cover, the effect is downgraded to a denial rather than
// dispatched, so an oversubscribed mandate fails the commitment closed.
func (s *Store) RecordCommitEffect(ctx context.Context, opID string, fence OpFence, c CommitClaim) (OperationEffect, bool, error) {
	var (
		out      sqlcgen.OperationEffect
		inserted bool
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, opID, fence)
		if err != nil {
			return err
		}
		existing, err := q.GetOperationEffectByKey(ctx, sqlcgen.GetOperationEffectByKeyParams{
			OperationID: opID, IdempotencyKey: strPtr(c.IdempotencyKey),
		})
		if err == nil {
			out = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("storage: look up commit effect %s: %w", opID, err)
		}

		status, verdict, reason := c.Status, c.GuardVerdict, c.GuardReason
		need := c.Need
		reserved := int64(0)
		var hold *orgSpendHold
		if c.Reserve && c.AmountMinor > 0 && cur.MandateID != nil {
			var refused string
			hold, refused, err = reserveSpend(ctx, q, cur, c.AmountMinor)
			if err != nil {
				return err
			}
			if refused != "" {
				// The commitment cleared the guard but the mandate or the workspace
				// month has no room for it. Deny rather than dispatch, and open no
				// need.
				status, verdict, reason, need = EffectDenied, "deny", refused, nil
			} else {
				reserved = c.AmountMinor
			}
		}

		var needID *string
		if need != nil {
			needID = strPtr(need.NeedID)
		}
		out, err = q.InsertCommitEffect(ctx, sqlcgen.InsertCommitEffectParams{
			OperationID: opID, Kind: c.Kind, Params: jsonOrEmptyObject(c.Params),
			Consequence: jsonOrEmptyObject(c.Consequence), AmountMinor: c.AmountMinor,
			GuardVerdict: verdict, GuardReason: reason, NeedID: needID,
			AuthorityVersion: c.AuthorityVersion, Status: status, IdempotencyKey: strPtr(c.IdempotencyKey),
		})
		if err != nil {
			return fmt.Errorf("storage: insert commit effect %s: %w", opID, err)
		}
		if err := stampSpendHold(ctx, q, &out, hold); err != nil {
			return err
		}
		if need != nil {
			effectIndex := int(out.EffectIndex)
			if _, err := q.CreateOperationNeed(ctx, sqlcgen.CreateOperationNeedParams{
				ID: need.NeedID, OperationID: opID, Kind: NeedCommitment,
				EffectIndex: int32PtrFromInt(&effectIndex), Question: need.Question,
				Fields: []byte("[]"), ActionDigest: need.ActionDigest, ExpiresAt: need.ExpiresAt,
			}); err != nil {
				return fmt.Errorf("storage: create commit need %s: %w", opID, err)
			}
		}

		adv := OpAdvance{Events: eventsOf(c.Event)}
		params := advanceParams(cur, cur.Status, adv)
		params.EffectsClaimed = cur.EffectsClaimed + 1
		params.SpendReservedMinor = cur.SpendReservedMinor + reserved
		if _, err := q.UpdateOperation(ctx, params); err != nil {
			return fmt.Errorf("storage: update operation on commit %s: %w", opID, err)
		}
		if err := appendEvents(ctx, q, opID, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		inserted = true
		return nil
	})
	if err != nil {
		return OperationEffect{}, false, err
	}
	return operationEffectFromRow(out), inserted, nil
}
