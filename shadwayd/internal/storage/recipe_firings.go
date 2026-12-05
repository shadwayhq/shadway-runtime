package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Recipe step kinds, the journal's classification of a step.
const (
	RecipeStepStep  = "step"
	RecipeStepWrite = "write"
	RecipeStepWait  = "wait"
	RecipeStepAsk   = "ask"
	RecipeStepChild = "child"
)

// RecipeFiring is the durable record of one recipe run: the revision it pins
// (or the graph it carries) and the inputs it started with.
type RecipeFiring struct {
	OperationID          string
	OrgID                string
	Mode                 string
	CapabilityID         string
	CapabilityRevisionID string
	CapabilityName       string
	Inputs               []byte
	Outputs              []byte
	Written              []byte
	// Graph is the graph a firing of an app's own tool runs, generated from
	// the connector when it was called. Empty for a published revision.
	Graph     []byte
	CreatedAt time.Time
}

// NewRecipeFiring is the firing to record with its operation: a published
// revision, or a graph it carries.
type NewRecipeFiring struct {
	CapabilityID         string
	CapabilityRevisionID string
	CapabilityName       string
	Inputs               []byte
	Graph                []byte
}

// RecipeStep is one journaled step of a firing.
type RecipeStep struct {
	Seq         int
	NodeID      string
	Scope       string
	Kind        string
	Output      []byte
	ErrorCode   string
	EffectIndex *int
	CreatedAt   time.Time
}

// PinnedRecipeRevision is the revision of a capability a task's mandate
// pinned, with the capability's scope and name.
type PinnedRecipeRevision struct {
	Revision CapabilityRevision
	OrgID    string
	Mode     string
	Name     string
}

// PlaceRecipeFiring claims the recipe operation and records its firing in one
// transaction, so an operation never exists without the revision and inputs
// it runs. It mirrors ClaimOperation: a replay of an already-placed firing
// (the same execution key) returns the original operation and inserts
// nothing, and a claim over the mandate's open-operation cap is refused with
// ErrOperationLimit.
func (s *Store) PlaceRecipeFiring(ctx context.Context, n NewOperation, f NewRecipeFiring) (Operation, bool, error) {
	prohibitions, err := marshalStrings(n.Prohibitions)
	if err != nil {
		return Operation{}, false, fmt.Errorf("storage: place recipe firing: %w", err)
	}
	bounds := n.Bounds
	if len(bounds) == 0 {
		bounds = []byte("{}")
	}
	cap32 := int32(math.MaxInt32)
	if n.MaxOpenPerMandate > 0 {
		cap32 = int32(n.MaxOpenPerMandate)
	}
	var (
		base     sqlcgen.Operation
		inserted bool
	)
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
			return fmt.Errorf("storage: claim recipe operation %s: %w", n.ExecutionKey, err)
		}
		inserted = row.Inserted
		base = operationBaseFromClaim(row)
		if !inserted {
			return nil
		}
		if n.MandateID != "" {
			if err := q.SeedMandateUsage(ctx, n.MandateID); err != nil {
				return fmt.Errorf("storage: seed mandate usage %s: %w", n.MandateID, err)
			}
			affected, err := q.IncrementOpenOperations(ctx, sqlcgen.IncrementOpenOperationsParams{MandateID: n.MandateID, Cap: cap32})
			if err != nil {
				return fmt.Errorf("storage: raise open operations %s: %w", n.MandateID, err)
			}
			if affected == 0 {
				return ErrOperationLimit
			}
		}
		return q.InsertRecipeFiring(ctx, sqlcgen.InsertRecipeFiringParams{
			OperationID: base.ID, OrgID: n.OrgID, Mode: n.Mode, CapabilityID: strPtrOrNil(f.CapabilityID),
			CapabilityRevisionID: strPtrOrNil(f.CapabilityRevisionID), CapabilityName: f.CapabilityName,
			Inputs: jsonOrEmptyObject(f.Inputs), Graph: f.Graph,
		})
	})
	if err != nil {
		return Operation{}, false, err
	}
	return operationFromRow(base), inserted, nil
}

// GetRecipeFiring reads a firing by its operation id.
func (s *Store) GetRecipeFiring(ctx context.Context, operationID string) (RecipeFiring, error) {
	r, err := s.q.GetRecipeFiring(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RecipeFiring{}, ErrNotFound
	}
	if err != nil {
		return RecipeFiring{}, fmt.Errorf("storage: get recipe firing %s: %w", operationID, err)
	}
	return RecipeFiring{
		OperationID: r.OperationID, OrgID: r.OrgID, Mode: r.Mode, CapabilityID: derefStr(r.CapabilityID),
		CapabilityRevisionID: derefStr(r.CapabilityRevisionID), CapabilityName: r.CapabilityName,
		Inputs: r.Inputs, Outputs: r.Outputs, Written: r.Written, Graph: r.Graph, CreatedAt: r.CreatedAt,
	}, nil
}

// PinnedRecipeRevision resolves the revision of a named capability that the
// task's mandate pinned. ErrNotFound when the mandate pinned no such
// capability.
func (s *Store) PinnedRecipeRevision(ctx context.Context, taskID, name string) (PinnedRecipeRevision, error) {
	r, err := s.q.GetPinnedRecipeRevision(ctx, sqlcgen.GetPinnedRecipeRevisionParams{TaskID: taskID, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return PinnedRecipeRevision{}, ErrNotFound
	}
	if err != nil {
		return PinnedRecipeRevision{}, fmt.Errorf("storage: pinned revision of %q for %s: %w", name, taskID, err)
	}
	rev := revisionFromRow(sqlcgen.CapabilityRevision{
		ID: r.ID, CapabilityID: r.CapabilityID, Revision: r.Revision, Description: r.Description,
		Risk: r.Risk, Effect: r.Effect, InputSchema: r.InputSchema, OutputSchema: r.OutputSchema,
		Authorize: r.Authorize, Verify: r.Verify, Idempotency: r.Idempotency, SchemaHash: r.SchemaHash,
		CreatedAt: r.CreatedAt, Consequence: r.Consequence, Impacts: r.Impacts,
		MaterialAmountMinor: r.MaterialAmountMinor, Kind: r.Kind, Graph: r.Graph, GraphHash: r.GraphHash,
		CreatedBy: r.CreatedBy,
	})
	return PinnedRecipeRevision{Revision: rev, OrgID: r.CapabilityOrgID, Mode: r.CapabilityMode, Name: r.CapabilityName}, nil
}

// ListRecipeSteps reads a firing's journal in walk order.
func (s *Store) ListRecipeSteps(ctx context.Context, operationID string) ([]RecipeStep, error) {
	rows, err := s.q.ListRecipeSteps(ctx, operationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list recipe steps %s: %w", operationID, err)
	}
	out := make([]RecipeStep, len(rows))
	for i, r := range rows {
		out[i] = recipeStepFromRow(r)
	}
	return out, nil
}

// AppendRecipeSteps journals steps under the operation fence: a driver that
// lost its lease writes nothing. A step already journaled at the same seq is
// kept as first written.
func (s *Store) AppendRecipeSteps(ctx context.Context, operationID string, fence OpFence, steps []RecipeStep) error {
	if len(steps) == 0 {
		return nil
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := lockOperation(ctx, q, operationID, fence); err != nil {
			return err
		}
		return insertRecipeSteps(ctx, q, operationID, steps)
	})
}

// SetRecipeFiringOutputs records what a firing returned and journals its last
// steps, under the fence, just before the driver settles the operation.
func (s *Store) SetRecipeFiringOutputs(ctx context.Context, operationID string, fence OpFence, outputs []byte, steps []RecipeStep) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := lockOperation(ctx, q, operationID, fence); err != nil {
			return err
		}
		if err := insertRecipeSteps(ctx, q, operationID, steps); err != nil {
			return err
		}
		return q.SetRecipeFiringOutputs(ctx, sqlcgen.SetRecipeFiringOutputsParams{OperationID: operationID, Outputs: jsonOrEmptyObject(outputs)})
	})
}

// MarkRecipeWriteDispatching moves an authorized write to dispatching and
// journals the steps that led to it, in one fenced transaction: the record
// that a dispatch is about to happen and the reads it was computed from
// commit together, so a takeover reconciles this write rather than repeating
// it.
func (s *Store) MarkRecipeWriteDispatching(ctx context.Context, operationID string, fence OpFence, effectIndex int, at time.Time, steps []RecipeStep) (OperationEffect, error) {
	var out sqlcgen.OperationEffect
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := lockOperation(ctx, q, operationID, fence); err != nil {
			return err
		}
		if err := insertRecipeSteps(ctx, q, operationID, steps); err != nil {
			return err
		}
		eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{OperationID: operationID, EffectIndex: int32(effectIndex)})
		if err != nil {
			return fmt.Errorf("storage: lock effect %s/%d: %w", operationID, effectIndex, err)
		}
		if !effectTransitionAllowed(eff.Status, EffectDispatching) {
			return fmt.Errorf("%w: effect %s -> %s", ErrIllegalTransition, eff.Status, EffectDispatching)
		}
		at = at.UTC()
		out, err = q.UpdateOperationEffect(ctx, effectUpdateParams(eff, EffectDispatching, eff.Resolution, &at, eff.ResolvedAt))
		if err != nil {
			return fmt.Errorf("storage: mark recipe write dispatching %s/%d: %w", operationID, effectIndex, err)
		}
		return nil
	})
	if err != nil {
		return OperationEffect{}, err
	}
	return operationEffectFromRow(out), nil
}

// RecipeWriteOutcome is how a dispatched write ended. Indeterminate records
// that the connector could not say (the effect passes through indeterminate
// before resolving); Resolution is applied or not_applied. Steps are the
// journal rows the outcome completes, and Written, when set, is the record the
// write produced, for trigger echo detection.
type RecipeWriteOutcome struct {
	EffectIndex   int
	Indeterminate bool
	Resolution    string
	Detail        []byte
	Error         string
	Steps         []RecipeStep
	Written       []byte
}

// CompleteRecipeWrite resolves a dispatched write in one fenced transaction:
// the effect moves through executed (or indeterminate) to resolved, its spend
// is committed or released, the operation's counters move, and the journal
// records the step, so a takeover finds either the whole outcome or none of it.
func (s *Store) CompleteRecipeWrite(ctx context.Context, operationID string, fence OpFence, o RecipeWriteOutcome) (Operation, error) {
	var out sqlcgen.Operation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockOperation(ctx, q, operationID, fence)
		if err != nil {
			return err
		}
		eff, err := q.GetOperationEffectForUpdate(ctx, sqlcgen.GetOperationEffectForUpdateParams{OperationID: operationID, EffectIndex: int32(o.EffectIndex)})
		if err != nil {
			return fmt.Errorf("storage: lock effect %s/%d: %w", operationID, o.EffectIndex, err)
		}
		mid := EffectExecuted
		if o.Indeterminate {
			mid = EffectIndeterminate
		}
		if eff.Status == EffectDispatching {
			params := effectUpdateParams(eff, mid, "", eff.DispatchingAt, nil)
			params.Detail, params.Error = jsonOrEmptyObject(o.Detail), o.Error
			if eff, err = q.UpdateOperationEffect(ctx, params); err != nil {
				return fmt.Errorf("storage: settle recipe write %s/%d: %w", operationID, o.EffectIndex, err)
			}
		}
		if !effectTransitionAllowed(eff.Status, EffectResolved) {
			return fmt.Errorf("%w: effect %s -> %s", ErrIllegalTransition, eff.Status, EffectResolved)
		}
		now := time.Now().UTC()
		params := effectUpdateParams(eff, EffectResolved, o.Resolution, eff.DispatchingAt, &now)
		params.Detail, params.Error = jsonOrEmptyObject(o.Detail), o.Error
		if eff, err = q.UpdateOperationEffect(ctx, params); err != nil {
			return fmt.Errorf("storage: resolve recipe write %s/%d: %w", operationID, o.EffectIndex, err)
		}

		reserved, committed := cur.SpendReservedMinor, cur.SpendCommittedMinor
		if eff.AmountMinor > 0 && cur.MandateID != nil {
			switch o.Resolution {
			case ResolutionApplied:
				if err := q.CommitMandateSpend(ctx, sqlcgen.CommitMandateSpendParams{MandateID: *cur.MandateID, Amount: eff.AmountMinor}); err != nil {
					return fmt.Errorf("storage: commit mandate spend %s: %w", operationID, err)
				}
				if err := settleOrgMonthSpend(ctx, q, cur, eff, true); err != nil {
					return err
				}
				reserved -= eff.AmountMinor
				committed += eff.AmountMinor
			case ResolutionNotApplied:
				if err := q.ReleaseMandateSpend(ctx, sqlcgen.ReleaseMandateSpendParams{MandateID: *cur.MandateID, Amount: eff.AmountMinor}); err != nil {
					return fmt.Errorf("storage: release mandate spend %s: %w", operationID, err)
				}
				if err := settleOrgMonthSpend(ctx, q, cur, eff, false); err != nil {
					return err
				}
				reserved -= eff.AmountMinor
			}
		}
		if reserved < 0 {
			reserved = 0
		}
		ev := OpEventWrite{Kind: "effect.settled", Data: mustJSON(map[string]any{"kind": eff.Kind, "status": EffectResolved, "resolution": o.Resolution})}
		adv := OpAdvance{Events: []OpEventWrite{ev}}
		upd := advanceParams(cur, cur.Status, adv)
		upd.SpendReservedMinor, upd.SpendCommittedMinor = reserved, committed
		if !o.Indeterminate && o.Resolution == ResolutionApplied {
			upd.EffectsExecuted = cur.EffectsExecuted + 1
		}
		if out, err = q.UpdateOperation(ctx, upd); err != nil {
			return fmt.Errorf("storage: update operation on recipe write %s: %w", operationID, err)
		}
		if err := appendEvents(ctx, q, operationID, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
		if err := insertRecipeSteps(ctx, q, operationID, o.Steps); err != nil {
			return err
		}
		if len(o.Written) > 0 {
			if err := q.AppendRecipeFiringWritten(ctx, sqlcgen.AppendRecipeFiringWrittenParams{OperationID: operationID, Item: o.Written}); err != nil {
				return fmt.Errorf("storage: record written item %s: %w", operationID, err)
			}
		}
		return nil
	})
	if err != nil {
		return Operation{}, err
	}
	return operationFromRow(out), nil
}

func insertRecipeSteps(ctx context.Context, q *sqlcgen.Queries, operationID string, steps []RecipeStep) error {
	for _, st := range steps {
		var idx *int32
		if st.EffectIndex != nil {
			v := int32(*st.EffectIndex)
			idx = &v
		}
		kind := st.Kind
		if kind == "" {
			kind = RecipeStepStep
		}
		if err := q.InsertRecipeStep(ctx, sqlcgen.InsertRecipeStepParams{
			OperationID: operationID, Seq: int32(st.Seq), NodeID: st.NodeID, Scope: st.Scope, Kind: kind,
			Output: jsonOrEmptyObject(st.Output), ErrorCode: st.ErrorCode, EffectIndex: idx,
		}); err != nil {
			return fmt.Errorf("storage: journal recipe step %s/%d: %w", operationID, st.Seq, err)
		}
	}
	return nil
}

func recipeStepFromRow(r sqlcgen.RecipeFiringStep) RecipeStep {
	st := RecipeStep{
		Seq: int(r.Seq), NodeID: r.NodeID, Scope: r.Scope, Kind: r.Kind, Output: r.Output,
		ErrorCode: r.ErrorCode, CreatedAt: r.CreatedAt,
	}
	if r.EffectIndex != nil {
		v := int(*r.EffectIndex)
		st.EffectIndex = &v
	}
	return st
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}
