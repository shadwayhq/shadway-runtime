// Package ledger is Shadway's append-only, hash-chained record of everything
// that happened: every action proposed, the mandate version it was judged
// against, the gateway's verdict, and where the result lives. One structure
// serves three masters that would otherwise drift apart —
//
//   - audit: a tamper-evident history an auditor (or a regulator, or a user
//     disputing a charge) can replay to see exactly what the agent was allowed
//     to do and did;
//   - billing: the meter. Active work is counted from ledger entries, not wall
//     clock, so a task that sleeps for three weeks bills for the minutes it
//     actually acted;
//   - training: the corpus. The same trace that proves what happened is the
//     record a future learning layer replays.
//
// Because one record feeds all three, it must be trustworthy. Entries are
// chained: each carries the hash of the one before it, so a silently altered or
// removed entry breaks the chain and is detectable. The chain is per task.
//
// Persistence is injected as a narrow [Appender] rather than owned here: the
// package computes and verifies the chain; the app decides where bytes land.
package ledger

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// Kinds classify what an [Entry] attests. The vocabulary separates the two
// things a naive audit trail conflates: that we invoked an effect, and that
// the effect is true in the world. Every kind is a new attestation appended to
// the same chain — never a revision of an earlier link.
const (
	// KindActionExecuted is the transport account: the action ran and this is
	// what the channel returned. An empty Entry.Kind means the same thing —
	// entries written before kinds existed are all executions, and omitting
	// the field keeps their digests (and so their chains) verifying unchanged.
	KindActionExecuted = "action.executed"
	// KindActionDisclosed is the execution account for a protected child
	// operation. It carries only the alias-bearing action, broker decision, and
	// authorization proof reference; never the protected value.
	KindActionDisclosed = "action.disclosed"
	// KindActionReconciled is the post-hoc judgment: what reconciliation found
	// to actually be true, carried in Entry.Observation. It follows the
	// execution entry it judges.
	KindActionReconciled = "action.reconciled"
	// KindInferenceCompleted attests one model call — which model answered,
	// through which provider, at what usage — carried in Entry.Inference. It
	// is its own link because inference is a real cost the task incurred
	// whether or not it led to an action: a truncated attempt whose output was
	// discarded is still recorded, so the chain accounts for every call.
	KindInferenceCompleted = "inference.completed"
	// KindRetrievalSearched attests one search against an evidence source,
	// carried in Entry.Retrieval: which instance, what the gateway ruled,
	// how many candidates came back, and what it cost. Titles and snippets
	// are never in the chain; they can hold salaries, health data, or pasted
	// credentials, and the append-only ledger must not become a content store.
	KindRetrievalSearched = "retrieval.searched"
	// KindRetrievalFetched attests one fetch from an evidence source: the ref
	// that was fetched, the gateway ruling, and the artifact it produced.
	KindRetrievalFetched = "retrieval.fetched"
	// KindActionDenied attests a proposed action the gateway or requirements
	// layer refused: it carries the Action and the deciding Decision, and never
	// a ResultRef, because nothing ran. Splitting it from KindActionExecuted is
	// the whole point of the audit fix — "denied" must never read as "executed".
	KindActionDenied = "action.denied"
	// KindActionRejected attests a model proposal that never became an action:
	// an unknown tool, wrong params for the named tool, or a nameless call. It
	// carries the Rejection, and no Action/Decision, because the proposal failed
	// before the gateway ever saw it.
	KindActionRejected = "action.rejected"
	// KindInferenceFailed attests one model call that did not yield a usable
	// completion — a transient fault, a rate limit, or a malformed response —
	// carried in InferenceFailure. Its counterpart KindInferenceCompleted
	// attests a call that returned; together they account for every physical
	// request, one durable entry apiece.
	KindInferenceFailed = "inference.failed"
	// KindLoopNote attests a runtime control event that is neither an action nor
	// an inference: an await that bound or was refused, a planning backoff, a
	// no-progress circuit break, a rejected success claim. It carries a
	// LoopEvent. These were previously written as empty-kind entries that the
	// storage layer silently booked as executions.
	KindLoopNote = "loop.note"
	// KindOperationOpened attests that an action started a durable operation:
	// it names the placing action and carries a ResultRef to the operation
	// ("operation://op_..."), never a terminal outcome. It is split from
	// KindActionExecuted for the same honesty reason the others are — the audit
	// must read "opened a long-lived process" as distinct from "completed an
	// effect". The operation's own outcome is attested later by its runtime, not
	// by rewriting this entry.
	KindOperationOpened = "operation.opened"
)

// Rejection is the account of a model proposal that failed before it could
// become an action, on a [KindActionRejected] entry. It records exactly what
// the model asked for so an auditor — and the planner, next turn — can see why
// nothing ran.
type Rejection struct {
	// Proposal is the raw thing the model emitted, unjudged.
	Proposal shadway.ProposedAction `json:"proposal"`
	// Reason is the machine tag for the failure: "unknown_tool",
	// "schema_mismatch", or "unparseable".
	Reason string `json:"reason"`
	// Fields names the offending params on a schema mismatch (missing, wrong
	// type, or undeclared), sorted. Empty for the other reasons.
	Fields []string `json:"fields,omitempty"`
}

// InferenceFailure is the account of one model call that did not return a usable
// completion, on a [KindInferenceFailed] entry. Message is the vendor's own
// error text, kept for operators; it is never surfaced to a user.
type InferenceFailure struct {
	// Class is the model driver's error classification ("transient",
	// "rate_limited", "malformed_response", "billing", ...).
	Class string `json:"class"`
	// Attempt is the zero-based attempt index within the wake.
	Attempt int `json:"attempt"`
	// Model, Provider, and RequestID identify the call when the vendor supplied
	// them; any may be empty on an early transport failure.
	Model     string `json:"model,omitempty"`
	Provider  string `json:"provider,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	// LatencyMillis is how long the physical request took before it failed.
	LatencyMillis int64 `json:"latency_millis,omitempty"`
	// Message is the vendor's error text, bounded, for operator diagnosis only.
	Message string `json:"message,omitempty"`
}

// LoopEvent is the account of a runtime control decision on a [KindLoopNote]
// entry. Code is the closed vocabulary of what happened; Detail is optional
// free text for the audit.
type LoopEvent struct {
	// Code names the control event: "await_signal", "await_refused",
	// "plan_truncated", "plan_unavailable", "plan_budget_exhausted",
	// "plan_rejected", "no_progress", "done_rejected", "unmatched_event",
	// "model_summary", "research_rejected".
	Code string `json:"code"`
	// Detail is optional context (which continuation, why an await was refused).
	Detail string `json:"detail,omitempty"`
}

// Retrieval is the account of one search or fetch against an evidence source
// on a [KindRetrievalSearched] or [KindRetrievalFetched] entry. Every field is
// an identifier, a hash, a count, or a cost. The retriever builds it; the
// durable loop appends it.
type Retrieval struct {
	// SourceInstanceID is the instance the request named.
	SourceInstanceID string `json:"source_instance_id"`
	// Allowed and Reason are the retrieval gateway's ruling. A denied request
	// is still ledgered: the chain must show the model asked.
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
	// MandateVersion pins the version the ruling was made against.
	MandateVersion int `json:"mandate_version"`
	// QueryDigest is the hex SHA-256 of the search query. Set on searches only.
	QueryDigest string `json:"query_digest,omitempty"`
	// CandidateCount and CandidateRefHashes describe a search's hits without
	// carrying their content: each hash is the hex SHA-256 of
	// "instance|external_id|version".
	CandidateCount     int      `json:"candidate_count,omitempty"`
	CandidateRefHashes []string `json:"candidate_ref_hashes,omitempty"`
	Truncated          bool     `json:"truncated,omitempty"`
	// RefHash is the hex SHA-256 of the fetched ref. Set on fetches only.
	RefHash string `json:"ref_hash,omitempty"`
	// ArtifactID is the artifact a fetch produced or resolved to.
	ArtifactID string `json:"artifact_id,omitempty"`
	// SHA256 is the fetched artifact's content hash.
	SHA256      string `json:"sha256,omitempty"`
	CostNanoUSD int64  `json:"cost_nano_usd"`
	// Error is the adapter's failure class when the request was allowed but
	// did not complete: "not_found", "too_large", "unsupported_filter",
	// "scope", or "failed". Empty on success and on denial.
	Error string `json:"error,omitempty"`
}

// Entry is one link in a task's chain. It is written once and never mutated;
// "corrections" are new entries, never edits. Hash is derived from every other
// field including PrevHash, which is what makes the chain tamper-evident.
type Entry struct {
	// Seq is the entry's position in its task chain, starting at 1. It is the
	// billing/audit cursor and must be gap-free per task.
	Seq int64 `json:"seq"`

	TaskID string `json:"task_id"`
	// OperationID is the deterministic agent-event identity supplied by the
	// durable loop. Application recorders persist it verbatim and enforce a
	// unique (TaskID, OperationID) constraint so replaying an at-least-once
	// recording step returns the original entry instead of extending the chain.
	// Empty is retained for entries written before operation identities existed.
	OperationID string `json:"operation_id,omitempty"`

	// Kind classifies the attestation (see the Kind constants). Empty reads as
	// [KindActionExecuted] for pre-kind entries; writers SHOULD set it
	// explicitly.
	Kind string `json:"kind,omitempty"`

	// Action is what the model proposed. Decision is what the gateway ruled.
	// Recording both, together, is the point: the proposal and its adjudication
	// are inseparable in the audit story.
	Action   shadway.Action   `json:"action"`
	Decision shadway.Decision `json:"decision"`

	// Observation is the reconciliation judgment on a [KindActionReconciled]
	// entry: the world-truth counterpart to the execution entry's Decision +
	// ResultRef. Nil on every other kind.
	Observation *shadway.Observation `json:"observation,omitempty"`
	// Recovery is the signed-policy response selected for the classified
	// outcome, when one was needed.
	Recovery *shadway.RecoveryDecision `json:"recovery,omitempty"`

	// Inference is the model-call account on a [KindInferenceCompleted] entry.
	// Nil on every other kind. Omitted from the digest when nil, so entries
	// written before inference was recorded verify unchanged.
	Inference *shadway.InferenceUsage `json:"inference,omitempty"`

	// Retrieval is the evidence-source account on a [KindRetrievalSearched]
	// or [KindRetrievalFetched] entry. Nil on every other kind and omitted
	// from the digest when nil.
	Retrieval *Retrieval `json:"retrieval,omitempty"`

	// Consequence is the runtime's assessment of how consequential the executed
	// action was — the effect facts the requirements layer judged against.
	// Verification is the adversarial verifier's ruling, when one ran. Both ride
	// a [KindActionExecuted] entry beside its Action and Decision, so the audit
	// shows not just what the gateway allowed but how much was at stake and what
	// the last check found. Nil on every other kind, and nil on an execution with
	// no epistemic layer (the legacy path); omitted from the digest when nil, so
	// entries written before these columns existed verify unchanged.
	Consequence  *shadway.Consequence  `json:"consequence,omitempty"`
	Verification *shadway.Verification `json:"verification,omitempty"`

	// Rejection is the proposal account on a [KindActionRejected] entry.
	// InferenceFailure is the failed-call account on a [KindInferenceFailed]
	// entry. Loop is the control account on a [KindLoopNote] entry. Each is nil
	// on every other kind and omitted from the digest when nil, so entries
	// written before these columns existed verify unchanged.
	Rejection        *Rejection        `json:"rejection,omitempty"`
	InferenceFailure *InferenceFailure `json:"inference_failure,omitempty"`
	Loop             *LoopEvent        `json:"loop,omitempty"`

	// ResultRef points at the channel result (if the action executed), by
	// reference — the ledger holds pointers to evidence, never secrets or bulky
	// payloads.
	ResultRef string `json:"result_ref,omitempty"`

	// At is when the entry was recorded, captured by the caller from an injected
	// [shadway.Clock] and passed in, so the value is deterministic under replay.
	At time.Time `json:"at"`

	// PrevHash is the Hash of entry Seq-1 in this task (empty for the genesis
	// entry). Hash is this entry's own digest. Never set these by hand — use
	// [Link].
	PrevHash string `json:"prev_hash,omitempty"`
	Hash     string `json:"hash,omitempty"`
}

// Appender is the narrow persistence port: store an already-chained entry
// durably. Kept minimal on purpose — the ledger does not need querying or
// deletion, and offering them would invite exactly the mutation the chain
// exists to forbid. The app supplies the implementation (Postgres).
type Appender interface {
	// Append persists a fully-formed, already-hashed entry. Implementations MUST
	// enforce append-only uniqueness on (TaskID, Seq) and, when OperationID is
	// non-empty, (TaskID, OperationID). Re-appending the same OperationID MUST be
	// an idempotent success that leaves the original chain entry unchanged; a
	// conflicting payload for that identity MUST return an error.
	Append(ctx context.Context, e Entry) error
}

// Link seals an entry into the chain: it stamps Seq and PrevHash from prev
// (the task's current tail, or the zero Entry for genesis) and computes Hash
// over the canonical bytes. The returned entry is ready to [Appender.Append] and
// becomes the prev for the next call.
//
// Keeping chaining in one function means the digest is computed exactly one way,
// which is the whole basis of verifiability: writer and verifier must agree
// byte-for-byte.
func Link(prev, e Entry) (Entry, error) {
	if err := e.Validate(); err != nil {
		return Entry{}, err
	}
	e.Seq = prev.Seq + 1
	e.PrevHash = prev.Hash
	h, err := digest(e)
	if err != nil {
		return Entry{}, err
	}
	e.Hash = h
	return e, nil
}

// Verify recomputes the digest of e (as chained onto prev) and reports whether
// its stored Seq, PrevHash, and Hash are internally consistent. Walk a task's
// entries in order, feeding each as prev to the next, to validate the whole
// chain; the first inconsistency is the point of tampering.
func Verify(prev, e Entry) bool {
	if e.Seq != prev.Seq+1 || e.PrevHash != prev.Hash {
		return false
	}
	h, err := digest(e)
	return err == nil && h == e.Hash
}

// Validate enforces the payload invariants a kind must satisfy, so a kind can
// never lie about what happened: an execution names an action, a denial names
// one but carries no result, a rejection carries its proposal, an inference
// entry carries its usage or its failure. It is checked at [Link] time only, so
// a malformed entry never enters the chain.
//
// It is deliberately NOT re-run at [Verify] time. The hash already covers Kind
// and every payload field, so any mutation of a stored entry already breaks the
// chain; and older rows exist that predate this vocabulary (kindless notes the
// storage layer materialized as "action.executed" with no action name). Those
// rows must keep verifying exactly as written, which re-validating would break.
// An empty Kind is likewise left unconstrained here for the same reason.
func (e Entry) Validate() error {
	switch e.Kind {
	case "":
		return nil
	case KindActionExecuted, KindActionDisclosed:
		if e.Action.Name == "" {
			return fmt.Errorf("ledger: %s entry has no action name", e.Kind)
		}
	case KindActionDenied:
		if e.Action.Name == "" {
			return fmt.Errorf("ledger: %s entry has no action name", e.Kind)
		}
		if e.ResultRef != "" {
			return fmt.Errorf("ledger: %s entry carries a result ref", e.Kind)
		}
	case KindActionRejected:
		if e.Rejection == nil || e.Rejection.Reason == "" {
			return fmt.Errorf("ledger: %s entry has no rejection reason", e.Kind)
		}
	case KindActionReconciled:
		if e.Observation == nil {
			return fmt.Errorf("ledger: %s entry has no observation", e.Kind)
		}
	case KindInferenceCompleted:
		if e.Inference == nil {
			return fmt.Errorf("ledger: %s entry has no inference usage", e.Kind)
		}
	case KindInferenceFailed:
		if e.InferenceFailure == nil {
			return fmt.Errorf("ledger: %s entry has no inference failure", e.Kind)
		}
	case KindLoopNote:
		if e.Loop == nil || e.Loop.Code == "" {
			return fmt.Errorf("ledger: %s entry has no loop code", e.Kind)
		}
	case KindOperationOpened:
		if e.Action.Name == "" {
			return fmt.Errorf("ledger: %s entry has no action name", e.Kind)
		}
		if e.ResultRef == "" {
			return fmt.Errorf("ledger: %s entry has no operation ref", e.Kind)
		}
	case KindRetrievalSearched, KindRetrievalFetched:
		if e.Retrieval == nil {
			return fmt.Errorf("ledger: %s entry has no retrieval account", e.Kind)
		}
	default:
		return fmt.Errorf("ledger: unknown entry kind %q", e.Kind)
	}
	return nil
}

// digest hashes every field except Hash itself. PrevHash IS included, which is
// what threads the chain: altering any earlier entry changes its Hash, which is
// the next entry's PrevHash, which changes that entry's Hash, and so on — one
// edit invalidates everything downstream.
func digest(e Entry) (string, error) {
	e.Hash = ""
	b, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
