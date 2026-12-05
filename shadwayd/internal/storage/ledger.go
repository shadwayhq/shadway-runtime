package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ledger"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

var _ agent.Recorder = (*Recorder)(nil)

// Append implements ledger.Appender: it persists one already-sealed entry. The
// (task_id, seq) primary key keeps a task's chain gap-free and append-only;
// re-appending the same (task_id, operation_id) is an idempotent no-op, so an
// at-least-once recording step returns the original chain rather than extending
// it. org_id and mode are inherited from the entry's task, since the runtime's
// Entry does not carry them.
func (s *Store) Append(ctx context.Context, e ledger.Entry) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error { return appendEntry(ctx, q, e) })
}

func appendEntry(ctx context.Context, q *sqlcgen.Queries, e ledger.Entry) error {
	scope, err := q.GetTaskScope(ctx, e.TaskID)
	if err != nil {
		return fmt.Errorf("storage: scope for ledger task %s: %w", e.TaskID, err)
	}
	action, err := json.Marshal(e.Action)
	if err != nil {
		return fmt.Errorf("storage: marshal action: %w", err)
	}
	decision, err := json.Marshal(e.Decision)
	if err != nil {
		return fmt.Errorf("storage: marshal decision: %w", err)
	}
	// Observation stores as NULL when absent, mirroring the runtime's nil-omission
	// in the hashed bytes: the column and the digest agree on "not there".
	var observation []byte
	if e.Observation != nil {
		if observation, err = json.Marshal(e.Observation); err != nil {
			return fmt.Errorf("storage: marshal observation: %w", err)
		}
	}
	var recovery []byte
	if e.Recovery != nil {
		if recovery, err = json.Marshal(e.Recovery); err != nil {
			return fmt.Errorf("storage: marshal recovery: %w", err)
		}
	}
	var inference []byte
	if e.Inference != nil {
		if inference, err = json.Marshal(e.Inference); err != nil {
			return fmt.Errorf("storage: marshal inference: %w", err)
		}
	}
	var retrieval []byte
	if e.Retrieval != nil {
		if retrieval, err = json.Marshal(e.Retrieval); err != nil {
			return fmt.Errorf("storage: marshal retrieval: %w", err)
		}
	}
	var consequence []byte
	if e.Consequence != nil {
		if consequence, err = json.Marshal(e.Consequence); err != nil {
			return fmt.Errorf("storage: marshal consequence: %w", err)
		}
	}
	var verification []byte
	if e.Verification != nil {
		if verification, err = json.Marshal(e.Verification); err != nil {
			return fmt.Errorf("storage: marshal verification: %w", err)
		}
	}
	var rejection []byte
	if e.Rejection != nil {
		if rejection, err = json.Marshal(e.Rejection); err != nil {
			return fmt.Errorf("storage: marshal rejection: %w", err)
		}
	}
	var inferenceFailure []byte
	if e.InferenceFailure != nil {
		if inferenceFailure, err = json.Marshal(e.InferenceFailure); err != nil {
			return fmt.Errorf("storage: marshal inference failure: %w", err)
		}
	}
	var loop []byte
	if e.Loop != nil {
		if loop, err = json.Marshal(e.Loop); err != nil {
			return fmt.Errorf("storage: marshal loop: %w", err)
		}
	}
	// No kind default: a kindless entry booked as an execution is exactly the
	// audit lie this vocabulary exists to prevent. The runtime always sets a
	// kind; an empty one here is a programming error, not a value to guess.
	if e.Kind == "" {
		return fmt.Errorf("storage: ledger entry %s#%d has no kind", e.TaskID, e.Seq)
	}
	inserted, err := q.InsertLedgerEntry(ctx, sqlcgen.InsertLedgerEntryParams{
		TaskID:           e.TaskID,
		Seq:              e.Seq,
		OrgID:            scope.OrgID,
		Mode:             scope.Mode,
		OperationID:      e.OperationID,
		Kind:             e.Kind,
		Action:           action,
		Decision:         decision,
		Observation:      observation,
		Recovery:         recovery,
		Inference:        inference,
		Retrieval:        retrieval,
		Consequence:      consequence,
		Verification:     verification,
		Rejection:        rejection,
		InferenceFailure: inferenceFailure,
		Loop:             loop,
		ResultRef:        strPtr(e.ResultRef),
		At:               e.At,
		PrevHash:         strPtr(e.PrevHash),
		Hash:             e.Hash,
	})
	if err != nil {
		return fmt.Errorf("storage: append ledger entry %s#%d: %w", e.TaskID, e.Seq, err)
	}
	if inserted == 0 {
		if hasMeteredInference(e) {
			matches, err := q.LedgerAccountingMatches(ctx, sqlcgen.LedgerAccountingMatchesParams{
				TaskID: e.TaskID, OperationID: e.OperationID, Inference: inference, Verification: verification,
			})
			if err != nil {
				return fmt.Errorf("storage: compare replayed inference: %w", err)
			}
			if !matches {
				return errors.New("storage: inference accounting reconciliation conflict")
			}
		}
		return nil
	}
	for _, usage := range entryInferences(e) {
		if err := recordInference(ctx, q, scope, e.TaskID, e.OperationID, "ledger:"+e.Hash, usage); err != nil {
			return err
		}
	}
	return nil
}

// Recorder implements agent.Recorder over the ledger. On each event it seals a
// new entry onto the tail of the task's hash chain and appends it, all in one
// transaction so a reader never sees a half-linked chain.
//
// Continuity across runs: a mandate can pause and resume, and each resume is a
// new run with a new task. The first entry of a resumed run is sealed onto the
// PREVIOUS run's terminal hash, so the whole mandate is one cryptographically
// linked history even though its sequence numbers restart per run.
type Recorder struct {
	store *Store
	clock shadway.Clock
}

// NewRecorder builds a ledger-backed Recorder. The clock stamps each entry's
// time; because Record runs inside a durable step, that stamp is journaled and
// stable on replay.
func NewRecorder(s *Store, clock shadway.Clock) *Recorder {
	return &Recorder{store: s, clock: clock}
}

// Record seals and appends one ledger entry for an agent event.
func (r *Recorder) Record(ctx context.Context, taskID string, ev agent.Event) error {
	// The timestamp is part of the hashed content. Postgres timestamptz is UTC
	// with microsecond precision, so normalize the clock reading to exactly that
	// BEFORE hashing — otherwise the value hashed here (local zone, nanoseconds)
	// would differ from the value read back from the column, and the chain would
	// fail verification after a round-trip.
	at := r.clock.Now().UTC().Truncate(time.Microsecond)

	// The leak boundary sees the whole event before any of it is sealed into the
	// chain. The ledger holds the action's params and the model's own prose, so it
	// is the durable surface most likely to catch a value that escaped the alias.
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("storage: marshal ledger event %s: %w", taskID, err)
	}
	if err := r.store.checkDurable(ctx, "ledger", payload); err != nil {
		return err
	}

	return r.store.withTx(ctx, func(q *sqlcgen.Queries) error {
		prev, err := chainPrev(ctx, q, taskID)
		if err != nil {
			return err
		}
		// The event states its own kind; the ledger vocabulary mirrors it one to
		// one, so no inference from payload shape happens here.
		sealed, err := ledger.Link(prev, ledger.Entry{
			TaskID:           taskID,
			OperationID:      ev.ID,
			Kind:             string(ev.EffectiveKind()),
			Action:           ev.Action,
			Decision:         ev.Decision,
			Observation:      ev.Observation,
			Recovery:         ev.Recovery,
			Inference:        ev.Inference,
			Retrieval:        ev.Retrieval,
			Consequence:      ev.Consequence,
			Verification:     ev.Verification,
			Rejection:        ev.Rejection,
			InferenceFailure: ev.InferenceFailure,
			Loop:             ev.Loop,
			ResultRef:        resultRef(ev.Result),
			At:               at,
		})
		if err != nil {
			return fmt.Errorf("storage: link ledger entry %s: %w", taskID, err)
		}
		return appendEntry(ctx, q, sealed)
	})
}

// chainPrev returns the entry to seal the next one onto: this task's own tail
// if it has entries, otherwise the previous run's terminal hash (so a resumed
// run links onto the run before it), otherwise the zero entry for a mandate's
// very first entry. The returned prev always has Seq 0 at a run boundary, so the
// resumed run's sequence still starts at 1 while its hash continues the chain.
func chainPrev(ctx context.Context, q *sqlcgen.Queries, taskID string) (ledger.Entry, error) {
	tail, err := q.GetLedgerTail(ctx, taskID)
	switch {
	case err == nil:
		return ledger.Entry{Seq: tail.Seq, Hash: tail.Hash}, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return ledger.Entry{}, fmt.Errorf("storage: read ledger tail %s: %w", taskID, err)
	}
	// This task has no entries yet: it is a run's first entry. Seed the chain
	// with the previous run's terminal hash if there is one.
	prevHash, err := q.GetPreviousRunTail(ctx, taskID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return ledger.Entry{}, nil // the mandate's very first entry
	case err != nil:
		return ledger.Entry{}, fmt.Errorf("storage: read previous run tail %s: %w", taskID, err)
	default:
		return ledger.Entry{Seq: 0, Hash: prevHash}, nil
	}
}

// ListLedgerByTask returns one task's chain in order, reconstructed into
// ledger.Entry so a caller can walk it with ledger.Verify or meter it.
func (s *Store) ListLedgerByTask(ctx context.Context, taskID string) ([]ledger.Entry, error) {
	rows, err := s.q.ListLedgerByTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("storage: list ledger %s: %w", taskID, err)
	}
	out := make([]ledger.Entry, 0, len(rows))
	for _, row := range rows {
		e, err := ledgerEntryFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// ListLedgerByMandate returns every entry across all of a mandate's runs, in
// chain order, so a caller can verify the whole mandate as one chain.
func (s *Store) ListLedgerByMandate(ctx context.Context, mandateID string) ([]ledger.Entry, error) {
	rows, err := s.q.ListLedgerByMandate(ctx, mandateID)
	if err != nil {
		return nil, fmt.Errorf("storage: list mandate ledger %s: %w", mandateID, err)
	}
	out := make([]ledger.Entry, 0, len(rows))
	for _, row := range rows {
		e, err := ledgerEntryFromRow(sqlcgen.LedgerEntry(row))
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func ledgerEntryFromRow(row sqlcgen.LedgerEntry) (ledger.Entry, error) {
	e := ledger.Entry{
		Seq:         row.Seq,
		TaskID:      row.TaskID,
		OperationID: row.OperationID,
		Kind:        row.Kind,
		ResultRef:   derefStr(row.ResultRef),
		// Normalize back to UTC to match how it was hashed on write.
		At:       row.At.UTC(),
		PrevHash: derefStr(row.PrevHash),
		Hash:     row.Hash,
	}
	if err := json.Unmarshal(row.Action, &e.Action); err != nil {
		return ledger.Entry{}, fmt.Errorf("storage: unmarshal action %s#%d: %w", row.TaskID, row.Seq, err)
	}
	if err := json.Unmarshal(row.Decision, &e.Decision); err != nil {
		return ledger.Entry{}, fmt.Errorf("storage: unmarshal decision %s#%d: %w", row.TaskID, row.Seq, err)
	}
	if len(row.Observation) > 0 {
		var obs shadway.Observation
		if err := json.Unmarshal(row.Observation, &obs); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal observation %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Observation = &obs
	}
	if len(row.Recovery) > 0 {
		var recovery shadway.RecoveryDecision
		if err := json.Unmarshal(row.Recovery, &recovery); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal recovery %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Recovery = &recovery
	}
	if len(row.Inference) > 0 {
		var inference shadway.InferenceUsage
		if err := json.Unmarshal(row.Inference, &inference); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal inference %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Inference = &inference
	}
	if len(row.Retrieval) > 0 {
		var retrieval ledger.Retrieval
		if err := json.Unmarshal(row.Retrieval, &retrieval); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal retrieval %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Retrieval = &retrieval
	}
	if len(row.Consequence) > 0 {
		var consequence shadway.Consequence
		if err := json.Unmarshal(row.Consequence, &consequence); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal consequence %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Consequence = &consequence
	}
	if len(row.Verification) > 0 {
		var verification shadway.Verification
		if err := json.Unmarshal(row.Verification, &verification); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal verification %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Verification = &verification
	}
	if len(row.Rejection) > 0 {
		var rejection ledger.Rejection
		if err := json.Unmarshal(row.Rejection, &rejection); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal rejection %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Rejection = &rejection
	}
	if len(row.InferenceFailure) > 0 {
		var inferenceFailure ledger.InferenceFailure
		if err := json.Unmarshal(row.InferenceFailure, &inferenceFailure); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal inference failure %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.InferenceFailure = &inferenceFailure
	}
	if len(row.Loop) > 0 {
		var loop ledger.LoopEvent
		if err := json.Unmarshal(row.Loop, &loop); err != nil {
			return ledger.Entry{}, fmt.Errorf("storage: unmarshal loop %s#%d: %w", row.TaskID, row.Seq, err)
		}
		e.Loop = &loop
	}
	return e, nil
}

// resultRef returns a stable pointer to a channel result for the ledger, which
// holds references to evidence, never the result payload itself. A non-empty
// Proof is that reference. A result that opened an operation without one (a
// rule hold, an action request) is pointed at by its operation: the ledger
// requires operation.opened to carry a ref, and an approved hold that had none
// failed the job instead of placing the call.
func resultRef(r *shadway.Result) string {
	switch {
	case r == nil:
		return ""
	case r.Proof != "":
		return r.Proof
	case r.Operation != nil && r.Operation.ID != "":
		return "operation://" + r.Operation.ID
	}
	return ""
}
