package ledger

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// TraceSink receives a task's [Trace] for offline use — a training corpus, an
// eval/RL environment, an analytics pipeline. It is deliberately out-of-band and
// best-effort: the same entries that serve audit and billing are projected once
// more for learning, and nothing in the durable loop depends on a sink call
// succeeding. An app implements this; the ledger only defines the shape and how a
// trace is assembled, so the export schema is fixed here and can be consumed
// before any concrete sink exists.
type TraceSink interface {
	Export(ctx context.Context, t Trace) error
}

// Trace is the exported record for one task: a small header plus the ordered
// steps. It is intentionally a thin, stable schema now — the substrate a pipeline
// can start consuming immediately — with room to layer the richer,
// observation-level trace (the prompts the model actually saw) on later without
// breaking this shape.
type Trace struct {
	TaskID string      `json:"task_id"`
	Steps  []TraceStep `json:"steps"`
	// Active is the billable active time over these steps (see [Meter]), carried
	// so a consumer need not re-derive it.
	Active time.Duration `json:"active"`
	// Verified reports whether the underlying hash chain passed [Verify] at export
	// time. A broken chain is exported with Verified=false rather than dropped: a
	// learning or audit pipeline must be able to SEE a tampered task, flagged, not
	// have it silently disappear.
	Verified bool `json:"verified"`
}

// TraceStep is one entry projected for export: what the model proposed, what the
// gateway ruled, when, and a pointer to any result evidence. It carries no
// secrets and no bulky payloads — the same discipline as the ledger [Entry] it
// derives from.
type TraceStep struct {
	Seq         int64            `json:"seq"`
	OperationID string           `json:"operation_id,omitempty"`
	At          time.Time        `json:"at"`
	Action      shadway.Action   `json:"action"`
	Decision    shadway.Decision `json:"decision"`
	ResultRef   string           `json:"result_ref,omitempty"`
}

// BuildTrace assembles a [Trace] from a task's entries in Seq order: it verifies
// the chain, meters active time with the given [Meter], and projects each entry
// into a [TraceStep].
//
// It never rejects a broken chain — it reports Verified=false — for the reason
// stated on [Trace.Verified]: a trace consumer must be able to observe a tampered
// task, clearly marked, rather than have it vanish. The caller passes entries
// already ordered by Seq (for example from a store's list query); ordering is the
// store's contract, and BuildTrace verifies the chain exactly as given.
func BuildTrace(taskID string, entries []Entry, meter Meter) Trace {
	steps := make([]TraceStep, 0, len(entries))
	verified := true

	var prev Entry
	for _, e := range entries {
		if !Verify(prev, e) {
			verified = false
		}
		prev = e
		steps = append(steps, TraceStep{
			Seq:         e.Seq,
			OperationID: e.OperationID,
			At:          e.At,
			Action:      e.Action,
			Decision:    e.Decision,
			ResultRef:   e.ResultRef,
		})
	}

	return Trace{
		TaskID:   taskID,
		Steps:    steps,
		Active:   meter.Active(entries),
		Verified: verified,
	}
}
