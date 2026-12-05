package agent

import (
	"context"
	"time"
)

// OperationRef is the parent's handle on one durable operation it opened. It
// carries only identity and provenance, never the operation's state. The state
// lives with the runtime and is pulled as an [OperationSnapshot] at compile
// time. The reference rides in [State.Operations] across sleeps so a resumed
// task knows what it is still waiting on without replaying the operation's own
// history.
type OperationRef struct {
	// ID is the operation's public identifier ("op_..."), matching the
	// [shadway.OperationPlacement] the placing action returned.
	ID string `json:"id"`
	// Kind names the operation's driver ("browser.run", "phone.call").
	Kind string `json:"kind"`
	// CausedBy is the execution event id of the action that placed the
	// operation. It is the receipt this reference hangs from, the same way a
	// continuation's CausedBy works.
	CausedBy string `json:"caused_by"`
	// OpenedAt is when the placing action executed.
	OpenedAt time.Time `json:"opened_at"`
}

// OperationSnapshot is the bounded, summarized view of a live operation the
// compiler folds into the planner's prompt. It is deliberately small: the
// parent plans against an operation's progress, not its transcript, so a
// 45-minute call with thousands of internal turns still costs the parent a
// paragraph. The runtime, not the model, produces it, and it never carries the
// operation's raw event stream or any secret.
type OperationSnapshot struct {
	// ID and Kind identify the operation, matching its [OperationRef].
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Status is the operation's runtime status ("running", "waiting_input",
	// "completed", ...). Phase is the driver's own free-text sub-state
	// ("dialing", "on_hold", "navigating") with no runtime meaning.
	Status string `json:"status"`
	Phase  string `json:"phase,omitempty"`
	// Progress is a short human-readable summary of where the operation stands.
	// The compiler bounds its length; the runtime keeps it terse.
	Progress string `json:"progress,omitempty"`
	// Facts are the operation's extracted, labelled findings so far (a quoted
	// price, a confirmation number). They are untrusted provider output until
	// the parent treats them otherwise; the compiler bounds their count.
	Facts []string `json:"facts,omitempty"`
	// Needs are the open asks blocking the operation: input, an approval, or a
	// commitment decision that only the parent (or a human via the parent) can
	// answer. A non-empty Needs is why a non-terminal operation woke the parent.
	Needs []OperationNeed `json:"needs,omitempty"`
	// Outcome is the terminal result summary, set only once Status is terminal.
	Outcome string `json:"outcome,omitempty"`
	// EvidenceRefs point at durable evidence (a recording, a screenshot key) for
	// the audit trail; pointers, never the artifacts.
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
	// Observed is set on a completed operation that changed nothing outside and
	// whose evidence records what it saw (a browser run that only read pages).
	// Its outcome is an observation, so it may settle any step it arrived
	// during, the way a read does.
	Observed bool `json:"observed,omitempty"`
	// UpdatedAt is when the snapshot's underlying state last changed.
	UpdatedAt time.Time `json:"updated_at"`
}

// OperationNeedKind classifies what an open operation need asks of the parent.
type OperationNeedKind string

const (
	// OperationNeedInput asks the parent (or a human) to supply a value the
	// operation cannot obtain itself, such as an OTP or an account number.
	OperationNeedInput OperationNeedKind = "input"
	// OperationNeedApproval asks the parent to authorize a specific pending
	// effect the operation has proposed but not dispatched.
	OperationNeedApproval OperationNeedKind = "approval"
	// OperationNeedCommitment asks the parent to rule on a binding commitment the
	// operation is about to make on the principal's behalf (agree to a price,
	// enroll). It is an approval whose stakes are a mandate-level commitment.
	OperationNeedCommitment OperationNeedKind = "commitment"
)

// OperationNeed is one open ask an operation is blocked on. The parent answers
// it out of band (through the operation runtime, not by proposing an action),
// so the snapshot carries only enough to decide: what kind of ask, its id, and
// a one-line summary. The answer's payload and any secret ride the runtime's
// own sealed channel, never through the planner's context.
type OperationNeed struct {
	Kind    OperationNeedKind `json:"kind"`
	NeedID  string            `json:"need_id"`
	Summary string            `json:"summary"`
}

// OperationReader is the parent loop's read-and-cancel port onto the operation
// runtime. It never advances an operation. Placement and driving belong to the
// runtime. It only summarizes open operations for the compiler and cancels them
// when the run ends. A nil reader is inert (see [Deps.Operations]).
type OperationReader interface {
	// Snapshots returns a bounded summary of each named operation, in one batched
	// read per wake. Unknown ids are omitted rather than erroring, so a
	// snapshot of an already-reaped operation degrades to "gone".
	Snapshots(ctx context.Context, ids []string) ([]OperationSnapshot, error)
	// CancelAll requests cancellation of every open operation the task owns,
	// with a reason recorded on each. It is best-effort and idempotent: the run
	// is ending regardless, and a slow provider cancel must not block the parent.
	CancelAll(ctx context.Context, taskID, reason string) error
}
