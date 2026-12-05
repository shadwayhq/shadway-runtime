package shadway

import "context"

// ObservationStatus is the reconciler's answer to "did the effect actually
// land?". It is a closed three-way set, and three is not a compromise: an
// effect either demonstrably happened, demonstrably did not, or the checker
// could not tell — there is no fourth answer.
type ObservationStatus string

const (
	// ObservationConfirmed: the effect is real — evidence shows it happened
	// (the email is in Sent, the run's artifact exists).
	ObservationConfirmed ObservationStatus = "confirmed"
	// ObservationRefuted: the effect did not happen, whatever the transport
	// said (the API returned 200 but nothing was booked).
	ObservationRefuted ObservationStatus = "refuted"
	// ObservationUnknown: reconciliation ran and still could not tell. This is
	// a first-class answer, not a failure: it surfaces to the planner, which
	// decides retry/replan/escalate — retrying an EFFECT is a business
	// decision the SDK refuses to make on its own.
	ObservationUnknown ObservationStatus = "unknown"
)

// Observation is a post-hoc judgment about what is actually true in the world,
// distinct from what an API returned. The distinction is the point: what the
// agent intended, what the transport said, and what actually happened are
// three different things, and the ledger records the second and third as
// separate entries (action.executed vs action.reconciled) so they can never
// be conflated.
//
// An observation's Output is verified knowledge either way the status falls:
// a confirmation verifies the intended effect, a refutation verifies what was
// found instead. Only unknown carries no knowledge.
type Observation struct {
	Status ObservationStatus `json:"status"`
	// Evidence points at what the judgment rests on (a Sent-folder message ID,
	// a run artifact URL) — a pointer into durable material, consistent with
	// the ledger's evidence discipline. Empty for unknown.
	Evidence string `json:"evidence,omitempty"`
	// Output is what reconciliation learned, as structured facts ("message_id":
	// ..., "delivered": true). The agent loop writes these into the task's
	// world state with verified status and this observation as provenance.
	Output map[string]any `json:"output,omitempty"`
}

// Reconciler is a channel's second half: given the execution that ran (with
// its resolved credential — checking the Sent folder needs the mailbox
// credential, which is why reconciliation lives channel-side, behind the
// proxy, and never in the loop) and the transport's account of it, go find out
// what is actually true.
//
// The proxy invokes it inside the same execution step when the transport
// outcome is ambiguous (an indeterminate result or a channel error), and on
// success too for a capability bound with VerifyReadAfterWrite. A reconciler
// MUST be read-only against the outside world — it verifies effects, never
// performs them — and MUST NOT leak the credential into the observation.
//
// execErr is the channel's transport error when one occurred (nil otherwise);
// transport is the channel's result, zero-valued when execErr consumed it.
// Return an error only for the reconciler's own infrastructure failure; "I
// checked and can't tell" is ObservationUnknown, not an error.
type Reconciler interface {
	Reconcile(ctx context.Context, ex Execution, transport Result, execErr error) (Observation, error)
}

// VerificationPolicy is how much checking a capability's actions get beyond
// the transport response, declared per binding at the composition root. The
// closed set grows here (authoritative-source, independent-confirmation,
// human) as real workloads demand richer policies; each new value is additive
// at this same seam.
type VerificationPolicy int

const (
	// VerifyNone trusts a clean transport result. Ambiguous outcomes (an
	// indeterminate result, a channel error) are still reconciled when the
	// binding has a reconciler — "we don't know" is never left standing when
	// a checker exists — but a clean success is taken at its word.
	VerifyNone VerificationPolicy = iota
	// VerifyReadAfterWrite reconciles SUCCESSES too: after a clean transport
	// result the reconciler re-reads the world to confirm the effect. For
	// high-consequence actions (money moved, offers accepted, messages sent to
	// counterparties) where "the API said OK" is not the same as "it is done".
	VerifyReadAfterWrite
)

func (p VerificationPolicy) String() string {
	switch p {
	case VerifyReadAfterWrite:
		return "read_after_write"
	default:
		return "none"
	}
}

// VerificationMethod records how a particular claim was checked. Policy says
// what a capability should do; Method records what a completed verification
// actually did.
type VerificationMethod string

const (
	VerificationReadAfterWrite VerificationMethod = "read_after_write"
	VerificationAuthoritative  VerificationMethod = "authoritative_source"
	VerificationIndependent    VerificationMethod = "independent"
	VerificationHuman          VerificationMethod = "human"
)
