// Package agent is the durable loop at the center of Shadway: the workflow that
// makes the model propose and the deterministic policy dispose.
//
// One task is one run of [Agent.Run], a DBOS workflow. On each wake the loop:
//
//  1. reloads the task — so an amendment to its mandate binds here — honors any
//     out-of-band pause or cancel command, and stops early if the mandate has
//     expired;
//  2. compiles a prompt through the [ContextCompiler] (the injected context
//     strategy; [DefaultCompiler] combines bounded recent history with durable
//     semantic state) and asks the
//     injected [Planner] for a [Plan] — zero or more actions to attempt now,
//     plus a directive for what to do next;
//  3. for each proposed action, asks the gateway for a [shadway.Decision] and
//     acts on it: Allow routes the action by its capability namespace to the
//     channel bound for it — with the credential from the task's matching
//     [shadway.Grant] — through the [Executor] (the credential proxy), Pause
//     notifies a human and waits durably for approval, Deny is recorded and fed
//     back to the model on the next wake;
//  4. records every proposal, decision, and result to the [Recorder];
//  5. applies the plan's directive: continue immediately, durably sleep, durably
//     await an external signal, or finish — succeeded (Done) or failed (Fail).
//
// The model only ever proposes. It never executes an action and never sees a
// credential; all authority comes from the signed mandate and is enforced by the
// gateway and the proxy, which this loop simply sequences.
//
// # Determinism
//
// [Agent.Run] is a DBOS workflow and obeys the workflow determinism contract
// (see the scheduler package). Every dependency call — planning, executing,
// recording, notifying, reading the clock, loading and saving state — happens
// inside a step, so on recovery DBOS replays recorded results and the loop
// re-executes to exactly the point it crashed. The loop's control flow depends
// only on step results and pure functions (the gateway is pure), never on the
// wall clock or ambient state. Consequently the in-memory State is rebuilt by
// replay, not read from the last database write; SaveState exists only to
// project progress for outside observers.
//
// The task, by contrast, is re-read at the top of every wake — each read is a
// step, so replay reproduces the exact sequence of task versions the run saw.
// That is what lets an authority amendment bind a run already in flight without
// breaking determinism.
//
// Because the loop's shape depends on [Config] (max wakes, timeouts), a change to
// that configuration changes the replay and MUST be accompanied by an
// application-version bump so DBOS does not resume an in-flight task onto
// incompatible logic.
//
// # Workflow identity
//
// Register [Agent.Run] with the scheduler and start each task with the task ID as
// the DBOS workflow ID:
//
//	dbos.RegisterWorkflow(rt.DBOS(), ag.Run)
//	dbos.RunWorkflow(rt.DBOS(), ag.Run, taskID, dbos.WithWorkflowID(taskID))
//
// The loop relies on that equality so an approval delivered to the task's
// workflow ID reaches the waiting run.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/gateway"
	"github.com/shadwayhq/shadway-runtime/ledger"
)

// Default loop bounds, applied when [Config] leaves them zero.
const (
	// DefaultMaxWakes bounds how many times the loop may re-plan before giving up,
	// so a model that keeps saying "continue" without making progress cannot spin
	// forever.
	DefaultMaxWakes = 50
	// DefaultApprovalTimeout is how long a paused task waits for a human before it
	// gives up. It is durable: the wait survives crashes and redeploys.
	DefaultApprovalTimeout = 24 * time.Hour
	// DefaultAdmissionWaitFloor is the shortest a platform-admission park sleeps. A
	// window that just opened (or a clock already past its RetryAt) yields a
	// non-positive wait; flooring it keeps the re-admit loop from spinning and, with
	// the mandate-expiry guard, bounds how long a deferred action can churn.
	DefaultAdmissionWaitFloor = time.Second
)

// Status is the terminal or resting state of a task.
type Status string

const (
	StatusRunning Status = "running" // actively looping
	// StatusDone means the planner declared the GOAL ACHIEVED (DirectiveDone). It is
	// the SDK's single, truthful success signal: a consumer may treat status ==
	// StatusDone as "succeeded" and everything else as "did not succeed" without
	// consulting domain-specific data. A planner that finishes WITHOUT achieving the
	// goal must NOT return Done — it returns DirectiveFail (see below), which lands in
	// StatusFailed. This split is deliberate: it makes "finished" and "succeeded"
	// impossible to conflate, so no app can silently report a non-success as a win.
	StatusDone    Status = "done"
	StatusPaused  Status = "paused"  // waited for a human and timed out; resumable
	StatusExpired Status = "expired" // the mandate expired before completion
	// StatusCanceled is a terminal stop by explicit out-of-band command (see
	// [Controller]): an operator ended the task deliberately. It is distinct from
	// StatusFailed — nothing was attempted and abandoned — and from StatusPaused —
	// a cancel does not resume. Like every non-Done status, it is not a success.
	StatusCanceled Status = "canceled"
	// StatusFailed is any terminal non-success: the planner declared the goal
	// unachievable (DirectiveFail), the loop reached its wake bound, or a fatal error
	// ended it. The Outcome's Summary distinguishes which; for a success/failure
	// decision they are the same — not Done.
	StatusFailed Status = "failed"
)

// Task is the SDK's generic view of one unit of long-lived work. The application
// supplies it through the [Store]; the SDK holds no task-specific knowledge.
type Task struct {
	ID      string          // also the DBOS workflow ID (see package doc)
	Family  string          // e.g. "cancel_subscription"; used in the prompt and telemetry
	Goal    string          // natural-language objective, seeded into the prompt
	Mandate shadway.Mandate // the signed authority governing this task

	// Guidance is the person's instructions for the task, newest last, and
	// ConfigVersion the configuration they belong to. Unlike the mandate they
	// are not authority: they say what the person wants done and how, and the
	// person adds to them while the task runs ("also read the comments").
	// They are reloaded every wake with the rest of the task.
	Guidance      []string
	ConfigVersion int

	// OrgID and Mode are the opaque tenancy labels the application files this task
	// under. The SDK does not interpret them; it carries them into prompt metadata
	// and telemetry so a downstream port (platform admission, accounting) can
	// attribute a model call to the tenant that owns the run. Empty on an
	// application that has no such notion.
	OrgID string
	Mode  string

	// Grants wire each capability this task can act through to the credential it
	// uses (see [shadway.Grant]): the loop routes every allowed action to the
	// channel bound for the action's namespace, carrying that grant's credential
	// reference. One task may hold many grants — browser work, email, and a phone
	// call under a single mandate. The set here should mirror the mandate's
	// Capabilities: the mandate grants the authority, these grant the wiring, and
	// the model sees neither.
	Grants []shadway.Grant

	// SourceGrants wire each evidence source instance this task retrieves from
	// to its credential (see [shadway.SourceBinding]). The set mirrors the
	// mandate's Sources: the mandate grants the authority, these grant the
	// wiring, and the model sees neither.
	SourceGrants []shadway.SourceBinding
}

// SourceGrant returns this task's binding for a source instance and whether
// one exists.
func (t Task) SourceGrant(sourceInstanceID string) (shadway.SourceBinding, bool) {
	if sourceInstanceID == "" {
		return shadway.SourceBinding{}, false
	}
	for _, b := range t.SourceGrants {
		if b.SourceInstanceID == sourceInstanceID {
			return b, true
		}
	}
	return shadway.SourceBinding{}, false
}

// Grant returns this task's grant for a capability namespace and whether one
// exists. An empty capability (an un-namespaced action) matches nothing.
func (t Task) Grant(capability string) (shadway.Grant, bool) {
	if capability == "" {
		return shadway.Grant{}, false
	}
	for _, g := range t.Grants {
		if g.Capability == capability {
			return g, true
		}
	}
	return shadway.Grant{}, false
}

// Event is one thing that happened on one wake: a proposed action, the gateway's
// decision, and — if it executed — the result. It is both the loop's memory (it
// feeds the next prompt) and the unit handed to the [Recorder].
//
// An event with a non-nil Observation is a RECONCILIATION event — the post-hoc
// judgment of what actually happened, recorded as its own entry immediately
// after the execution event it judges (its Action names the same action). The
// Recorder maps the two to distinct ledger entry kinds so the audit record
// never conflates "the API answered" with "the thing is true".
// EventKind classifies what an [Event] attests. It is stated explicitly rather
// than inferred from which payload field is set: a classification that depends
// on payload shape becomes ambiguous the moment two kinds share a field, and
// the ledger these events feed is hash-chained, so its meaning must not drift.
type EventKind string

const (
	// EventActionExecuted is the transport account of one proposed action: the
	// gateway's decision and, if it ran, what the channel returned.
	EventActionExecuted EventKind = "action.executed"
	// EventActionDisclosed attests that a broker-authorized protected value was
	// handed to its exact execution sink. Its action carries aliases and sink
	// metadata only; plaintext never enters the event.
	EventActionDisclosed EventKind = "action.disclosed"
	// EventActionReconciled is the post-hoc judgment of an executed action's
	// real-world effect, carried in Observation.
	EventActionReconciled EventKind = "action.reconciled"
	// EventInferenceCompleted is one model call — which model answered, at what
	// usage — carried in Inference. Recorded for every call, including one whose
	// output was discarded as truncated: the cost was incurred either way.
	EventInferenceCompleted EventKind = "inference.completed"
	// EventRetrievalSearched and EventRetrievalFetched are the resolver's account
	// of one search or fetch against an evidence source, carried in Retrieval.
	// They record identifiers, hashes, counts, and cost — never the titles or
	// snippets a source returned, which live only in per-wake staging.
	EventRetrievalSearched EventKind = "retrieval.searched"
	EventRetrievalFetched  EventKind = "retrieval.fetched"
	// EventActionDenied is a proposed action the gateway or requirements layer
	// refused: it carries the Action and the deciding Decision but no result,
	// because nothing ran. It is kept distinct from EventActionExecuted so the
	// audit never reads a denial as an execution.
	EventActionDenied EventKind = "action.denied"
	// EventActionRejected is a model proposal that never became an action — an
	// unknown tool, wrong params, or a nameless call — carried in Rejection.
	// The gateway never saw it.
	EventActionRejected EventKind = "action.rejected"
	// EventInferenceFailed is one model call that did not return a usable
	// completion, carried in InferenceFailure. Its counterpart
	// EventInferenceCompleted is a call that returned; together they account for
	// every physical request, one durable entry apiece.
	EventInferenceFailed EventKind = "inference.failed"
	// EventLoopNote is a runtime control event that is neither an action nor an
	// inference — an await that bound or was refused, a planning backoff, a
	// no-progress break — carried in Loop. These were previously written as
	// empty-kind entries the storage layer silently booked as executions.
	EventLoopNote EventKind = "loop.note"
	// EventOperationOpened attests that a placement-mode action started a durable
	// operation: the parent now owns an open [OperationRef] and a
	// [ContinuationOperation] wait. It is kept distinct from EventActionExecuted
	// so the audit reads a placement as the opening of a long-lived process, not
	// a completed effect — the operation's own outcome arrives later as its own
	// runtime record.
	EventOperationOpened EventKind = "operation.opened"
)

type Event struct {
	// ID is the deterministic identity of this logical audit event. Recorder
	// implementations MUST make Record idempotent on (taskID, ID): DBOS steps are
	// at-least-once, so a crash after the append but before the step checkpoint
	// may invoke Record again. Agent.Run always supplies a non-empty ID.
	ID   string `json:"id"`
	Wake int    `json:"wake"`
	// Kind is the explicit classification. Empty is read by [Event.EffectiveKind]
	// with the rule events carried before kinds existed, so persisted history
	// decodes unchanged; the loop always sets it on new events.
	Kind     EventKind        `json:"kind,omitempty"`
	Action   shadway.Action   `json:"action"`
	Decision shadway.Decision `json:"decision"`
	Result   *shadway.Result  `json:"result,omitempty"`
	// Observation, when set, makes this a reconciliation event; Result and
	// Decision are zero (they live on the execution event it follows).
	Observation *shadway.Observation      `json:"observation,omitempty"`
	Recovery    *shadway.RecoveryDecision `json:"recovery,omitempty"`
	// Inference is the model-call account on an EventInferenceCompleted event.
	Inference *shadway.InferenceUsage `json:"inference,omitempty"`
	// Retrieval is the evidence-source account on an EventRetrievalSearched or
	// EventRetrievalFetched event. Nil on every other kind.
	Retrieval *ledger.Retrieval `json:"retrieval,omitempty"`
	// Consequence is the runtime's assessment of the action on an execution
	// event, carried so an auditor can see how consequential the action was
	// judged to be and why the requirements layer asked what it did. Nil on
	// events with no assessed action.
	Consequence *shadway.Consequence `json:"consequence,omitempty"`
	// Verification is the adversarial verifier's judgment, set on an execution
	// event whose action required verification. Nil when none ran.
	Verification *shadway.Verification `json:"verification,omitempty"`
	// Rejection is the proposal account on an EventActionRejected event.
	// InferenceFailure is the failed-call account on an EventInferenceFailed
	// event. Loop is the control account on an EventLoopNote event. Each is nil
	// on every other kind.
	Rejection        *ledger.Rejection        `json:"rejection,omitempty"`
	InferenceFailure *ledger.InferenceFailure `json:"inference_failure,omitempty"`
	Loop             *ledger.LoopEvent        `json:"loop,omitempty"`
	Note             string                   `json:"note,omitempty"`
}

// EffectiveKind returns the event's kind, applying the pre-kind convention to
// an event that carries none: an observation made it a reconciliation, anything
// else was an execution. New events never rely on this — it exists so history
// written before kinds existed keeps its meaning.
func (e Event) EffectiveKind() EventKind {
	if e.Kind != "" {
		return e.Kind
	}
	if e.Observation != nil {
		return EventActionReconciled
	}
	return EventActionExecuted
}

// State is the mutable per-task record the loop reads on wake and writes after
// each action. Beyond the counters and the audit history it carries the
// layered state (Phase 3, see state.go): typed knowledge a [ContextCompiler]
// budgets over instead of replaying the transcript wholesale. All layered
// fields are zero-value-safe — an application that never writes them gets
// exactly the pre-Phase-3 behavior — and persist through the same [Store]
// (JSON columns are fine; the SDK never queries inside them).
type State struct {
	// Spent, ActionCount, and ReadActionCount feed the gateway's spend and action
	// limits. Spent is counted at authorization time (on Allow), so a
	// failing-and-retrying action cannot exceed a cap by never "succeeding".
	// ActionCount tallies consequential actions against the mandate-wide MaxActions;
	// ReadActionCount tallies read actions against MaxReadActions. They are separate
	// counters because read budgets and effect budgets are separate authority.
	Spent           int64 `json:"spent_minor"`
	ActionCount     int   `json:"action_count"`
	ReadActionCount int   `json:"read_action_count,omitempty"`

	// ConfigVersion is the task configuration the model last planned under,
	// so a change made while the task ran is pointed out on the next wake.
	ConfigVersion int `json:"config_version,omitempty"`

	// RetrievalCount and RetrievalSpentNanoUSD are the mandate-lifetime retrieval
	// tally the retrieval gateway's MaxRetrievals and MaxRetrievalSpendNanoUSD
	// limits are checked against. The resolver accumulates them on every allowed
	// retrieval and passes a snapshot to the Retriever; they persist across wakes
	// like the other budget counters. Kept apart from Spent/ActionCount because a
	// retrieval is neither a spend nor a consequential action — reading the world
	// is its own budget (slice 5).
	RetrievalCount        int   `json:"retrieval_count,omitempty"`
	RetrievalSpentNanoUSD int64 `json:"retrieval_spent_nano_usd,omitempty"`

	// CapabilityActions records the times of authorized actions per capability
	// namespace, feeding the gateway's per-capability count and rolling-window rate
	// limits. It is allocated only for capabilities with a rolling-window limit and
	// pruned to the current window on every authorized action. Zero-value (nil) = no
	// rolling-window accounting.
	CapabilityActions map[string][]time.Time `json:"capability_actions,omitempty"`
	// CapabilityActionCounts tracks lifetime authorized actions independently of
	// rolling timestamps, allowing old timestamps to be pruned without weakening
	// a per-capability lifetime ceiling.
	CapabilityActionCounts map[string]int `json:"capability_action_counts,omitempty"`
	// ConsecutiveFailures is the current run of executed-and-failed actions, feeding
	// failure-run escalation. Reconciliation, when present, decides whether the
	// real-world effect succeeded.
	ConsecutiveFailures int `json:"consecutive_failures,omitempty"`
	// PlanFailures is the current run of wakes whose planning exhausted its
	// truncation retries without a usable plan. It is kept apart from
	// ConsecutiveFailures on purpose: that counter is gateway input about
	// executed actions, and a model that cannot fit its answer in the budget is
	// a different fact from an action that ran and failed. The loop backs off
	// on it and pauses the run once it reaches Config.MaxPlanFailures.
	PlanFailures int `json:"plan_failures,omitempty"`
	// NoProgressWakes is the current run of wakes that planned but ran no action
	// and only continued — a spinning planner. Kept apart from PlanFailures (a
	// truncation/vendor counter): a model that plans fine yet never advances the
	// world is a different fact. The loop backs off on it and pauses the run once
	// it reaches Config.MaxPlanFailures.
	NoProgressWakes int `json:"no_progress_wakes,omitempty"`
	// OperationFailures is the current run of operations that ended
	// failed/indeterminate, reset by any completed one. It exists because an
	// async operation is invisible to ConsecutiveFailures: its PLACEMENT
	// returns OK (resetting that run), and its real outcome arrives later as a
	// signal — so a planner replacing a doomed operation after every failure
	// looks like uninterrupted success to every other counter. The loop pauses
	// the run at Config.MaxPlanFailures, same as the other escalations.
	OperationFailures int `json:"operation_failures,omitempty"`
	// RecoveryAttempts counts classified failures by action/condition. It is
	// durable so a crash cannot reset a retry budget.
	RecoveryAttempts map[string]int `json:"recovery_attempts,omitempty"`

	// History is the append-only audit record of the run. With a custom
	// compiler it STOPS being the default prompt payload — the record and the
	// context are different jobs — but it remains the loop's memory and the
	// unit handed to the [Recorder] regardless.
	History []Event `json:"history"`
	// Trimmed accounts for the oldest events dropped from History to keep a
	// months-long run's checkpoint bounded. The Recorder still holds them.
	Trimmed TrimmedHistory `json:"trimmed,omitzero"`

	// World, Commitments, and Working are the layered state: verified/asserted
	// facts, promises that bind future behavior, and the model's own plan
	// scratchpad (the one model-writable layer, via [Plan.Working]).
	World          WorldState     `json:"world,omitzero"`
	Commitments    []Commitment   `json:"commitments,omitempty"`
	Counterparties []Counterparty `json:"counterparties,omitempty"`
	Working        WorkingState   `json:"working,omitzero"`

	// Continuations are the open waits an executed action opened — a sent email's
	// reply, a placed call's callback. A DirectiveAwait binds to specific ones, so
	// a wait exists only when a real action created something to wait for, and an
	// inbound event satisfies a wait only when it matches the continuation that
	// wait is bound to. ParkedOn holds the ids the current park is waiting on.
	Continuations []Continuation `json:"continuations,omitempty"`
	ParkedOn      []string       `json:"parked_on,omitempty"`

	// PendingWake is an event the next run starts on instead of a cold start.
	// A runtime sets it when it reopens a finished task because of that event
	// (a reply after the job completed): without it the first wake would plan
	// from the old history alone and could finish again before reading the
	// event. Run consumes it on the first wake and clears it.
	PendingWake *Signal `json:"pending_wake,omitempty"`

	// Operations are the durable operations this task has opened and not yet seen
	// terminate — a placed browser run, a phone call in progress. Each is a
	// long-lived execution the runtime drives on the task's behalf; the parent
	// carries only the reference here and pulls a bounded snapshot at compile
	// time, never the operation's own event stream. A terminal operation is
	// dropped from this slice once its outcome has been folded into state.
	Operations []OperationRef `json:"operations,omitempty"`

	// OperationSnapshots is the per-wake staged view of the open Operations. The
	// loop reads it in one batched OperationReader.Snapshots step before compile,
	// and the compiler renders "operations in flight" from it. The json:"-" tag is
	// load-bearing, the same as Staging below: a snapshot carries a live
	// operation's progress and facts, which must never persist in a checkpoint. It
	// is rebuilt each wake from the runtime, so a resumed run reads current state.
	OperationSnapshots []OperationSnapshot `json:"-"`

	// Epistemic is the bounded working set for the case's understanding —
	// which issues, assertions, and needs this wake is working with, plus the
	// resolver's spend tallies. The canonical issues/assertions/evidence/needs
	// live in Postgres (0023); this rides in State across a sleep and the
	// EpistemicReader rebuilds it each wake, so it never grows without bound.
	// The per-wake EpistemicStaging is deliberately NOT here: it holds candidate
	// snippets and fetched spans that must never persist in a checkpoint.
	Epistemic EpistemicWorkingSet `json:"epistemic,omitzero"`

	// Staging is the per-wake epistemic scratch the reader loads and the
	// compiler renders the brief from. The json:"-" tag is load-bearing: it
	// keeps candidate snippets and fetched spans out of every SaveState, so a
	// checkpoint never becomes a shadow content store. The reader repopulates it
	// from the canonical record each wake, so a resumed run rebuilds it rather
	// than reading it back from state.
	Staging EpistemicStaging `json:"-"`

	// ProtectedInventory is the masked, model-safe list of protected values the
	// task may name by alias, staged each wake by the protected-inventory step and
	// rendered by the compiler. Unlike Staging it carries references only, never a
	// value or a projection, so it is safe to persist across a sleep. A slice, not
	// a map, so its order is replay-stable like the other layered state.
	ProtectedInventory []ProtectedRef `json:"protected_inventory,omitempty"`

	// Plan, Attempts, and Progress are the runtime-owned working set (see
	// workplan.go): what the task is doing, everything it has tried, and whether
	// it is getting anywhere. The model proposes plan changes; the runtime
	// validates them, records attempts from executed events, and measures
	// progress from state, so none of it depends on a transcript window.
	Plan       WorkPlan  `json:"plan,omitzero"`
	Attempts   []Attempt `json:"attempts,omitempty"`
	AttemptSeq int       `json:"attempt_seq,omitempty"`
	// Writes remembers each write that went through, by its exact params, so
	// an identical second one is caught even after Attempts folds or drops
	// the first (see duplicateWrite).
	Writes   []WriteRecord `json:"writes,omitempty"`
	Progress Progress      `json:"progress,omitzero"`

	Status  Status `json:"status"`
	Outcome string `json:"outcome,omitempty"`
}

// GatewayState projects the running counters the gateway's limits read out of the
// task's full state. The loop and the operation-invocation authorizer both build a
// gateway.State this way, so an in-call action is checked against the same spend,
// action, and rate tallies as a loop action.
func (s State) GatewayState() gateway.State {
	return gateway.State{
		SpentMinor:             s.Spent,
		ActionCount:            s.ActionCount,
		ReadActionCount:        s.ReadActionCount,
		CapabilityActions:      s.CapabilityActions,
		CapabilityActionCounts: s.CapabilityActionCounts,
		ConsecutiveFailures:    s.ConsecutiveFailures,
	}
}

// DirectiveKind is what the loop does after executing a plan's actions.
type DirectiveKind string

const (
	DirectiveContinue DirectiveKind = "continue" // re-plan immediately
	DirectiveSleep    DirectiveKind = "sleep"    // durably sleep, then re-plan
	DirectiveAwait    DirectiveKind = "await"    // durably wait for an external signal, then re-plan
	DirectiveDone     DirectiveKind = "done"     // finish the task having ACHIEVED the goal (-> StatusDone)
	// DirectiveFail finishes the task having NOT achieved the goal — the model tried
	// and could not (the account was already gone, the site blocked it, a login could
	// not complete). It is the honest counterpart to Done: a planner that cannot
	// complete its goal returns Fail (-> StatusFailed) rather than Done, so a
	// non-success can never be recorded as success. Reserve it for a decided business
	// failure; transient conditions should Sleep/Await and retry instead.
	DirectiveFail DirectiveKind = "fail"
	// DirectiveRequestInput pauses the task until the HUMAN provides something the
	// work cannot proceed without — a one-time code, a sign-in link, an account
	// password. The loop notifies the user out of band and durably awaits their
	// answer; see [InputRequest] for the contract, including how the answer itself
	// stays out of the SDK's persisted state.
	DirectiveRequestInput DirectiveKind = "request_input"
)

// Directive is the model's declaration of what happens after this wake's actions.
type Directive struct {
	Kind DirectiveKind `json:"kind"`
	// After is the sleep duration for DirectiveSleep.
	After time.Duration `json:"after,omitempty"`
	// Timeout bounds a DirectiveAwait wait; zero uses Config.ApprovalTimeout.
	Timeout time.Duration `json:"timeout,omitempty"`
	// ContinuationIDs names the open continuations a DirectiveAwait binds to. Empty
	// with exactly one open continuation binds to it; empty with several is
	// ambiguous and refused. A wait bound to nothing (no continuation open) is
	// refused too: there is nothing that could satisfy it.
	ContinuationIDs []string `json:"continuation_ids,omitempty"`
	// Summary is the human-readable outcome for a terminal directive — the achievement
	// for DirectiveDone, or the reason the goal could not be met for DirectiveFail.
	Summary string `json:"summary,omitempty"`
	// Input describes what to ask the human for; required for DirectiveRequestInput
	// and ignored otherwise.
	Input *InputRequest `json:"input,omitempty"`
	// Steps is a finish's result for each open work item: done with the
	// evidence that shows it, or dropped with the reason. Finishing closes the
	// plan; it is not a separate step the model can forget.
	Steps []PlanClose `json:"steps,omitempty"`
}

// InputKind classifies what an [InputField] is asking for, so the application can
// render the right surface: a code box, a paste-this-link field, a password field.
type InputKind string

const (
	InputCode     InputKind = "code"     // a short one-time code the user reads and types
	InputLink     InputKind = "link"     // a URL the user copies (never clicks) from a message
	InputPassword InputKind = "password" // the user's existing account password
	InputText     InputKind = "text"     // anything else (a security answer, a selection)

	// Protected kinds ask for durable PII the runtime files in the protected store
	// rather than the one-shot secret path. The answer is vaulted under the
	// principal's subject at the field's Slot; the model only ever learns a masked
	// fact and a task-scoped alias, never the value. Disclosure to a sink is a
	// separate, individually governed action.
	InputSSN           InputKind = "ssn"
	InputGovID         InputKind = "gov_id"
	InputInsuranceID   InputKind = "insurance_member_id"
	InputAccountNumber InputKind = "account_number"
	InputDocument      InputKind = "document"
)

// protectedInputKinds is the set of input kinds whose answers are vaulted as
// protected values instead of routed through the one-shot secret store. It is the
// authority both the agent and the resolving service consult, so the two agree on
// which answers must never ride a durable Signal in the clear.
var protectedInputKinds = map[InputKind]struct{}{
	InputSSN:           {},
	InputGovID:         {},
	InputInsuranceID:   {},
	InputAccountNumber: {},
	InputDocument:      {},
}

// IsProtected reports whether an input kind names durable protected PII. Such an
// answer is vaulted and surfaced to the model only as a masked fact and an alias.
func (k InputKind) IsProtected() bool {
	_, ok := protectedInputKinds[k]
	return ok
}

// InputChoice is one answer a person can pick for an [InputRequest] that is a
// decision between options. Picking it answers the request's first field with
// Label, so the resumed plan reads a choice exactly as it reads typed text.
type InputChoice struct {
	Label string `json:"label"`
	// Detail is what sets this option apart ("3 days after the deadline").
	Detail string `json:"detail,omitempty"`
	// Suggested marks the option the job would pick itself. At most one is.
	Suggested bool `json:"suggested,omitempty"`
}

// InputField is one value an [InputRequest] asks the human for.
type InputField struct {
	// Name identifies the field to whatever consumes the answer (for a browser-agent
	// channel, the vendor's interaction field name).
	Name string `json:"name"`
	// Label is the human-facing name of the field ("Account password").
	Label string    `json:"label,omitempty"`
	Kind  InputKind `json:"kind,omitempty"`
	// Slot is the dotted protected-store slot a protected answer is filed under
	// (e.g. "identity.ssn"). It is meaningful only for a protected Kind and names
	// where the value lives, never the value.
	Slot string `json:"slot,omitempty"`
}

// InputRequest describes something the task needs from the human before it can
// proceed — the "prove it's you" / "we need your password" moment of a long-lived
// task, made first-class so every application on the SDK handles it the same way.
//
// # How the answer flows (the secret-hygiene contract)
//
// The SDK carries the QUESTION, never the ANSWER. On DirectiveRequestInput the loop
// notifies the human (the notification holds the prompt, the field descriptions, and
// the deterministic resume topic) and durably awaits a [Signal] on that topic. The
// application collects the user's answer on its own surface, routes any secret
// out-of-band to wherever the consuming channel will pick it up (an in-process
// one-shot store — never a durable queue), and then wakes the topic with a Signal
// that is merely a ping: "the input is available now." DBOS persists Signals, so a
// password or OTP must never travel inside one, and the SDK never sees it at all.
//
// On the wake after a satisfied request, the loop sets Prompt.Meta["input_provided"]
// so the planner knows to consume the input (attempt the blocked action again)
// rather than re-request it. A request nobody answers within Timeout ends the run as
// [StatusPaused] — resumable, not failed.
type InputRequest struct {
	// Prompt is the human-facing explanation of what is needed and why, used as the
	// notification body ("Paramount+ emailed you a sign-in code — enter it to
	// continue.").
	Prompt string       `json:"prompt"`
	Fields []InputField `json:"fields,omitempty"`
	// Choices, when set, are the answers the person picks from. They can still
	// answer in their own words instead.
	Choices []InputChoice `json:"choices,omitempty"`
	// Timeout bounds the wait; zero uses Config.ApprovalTimeout.
	Timeout time.Duration `json:"timeout,omitempty"`
}

// Plan is one wake's output from the [Planner]: the actions to attempt, then the
// directive for what to do next.
type Plan struct {
	// Actions are the model's proposals, not yet judged or compiled. They are
	// [shadway.ProposedAction], never [shadway.Action]: the loop must compile each
	// through the [ProposalCompiler] before it can reach the gateway, and a
	// proposal that fails to compile never becomes an action at all. That type
	// gap is what keeps a malformed or hallucinated proposal out of the world.
	Actions []shadway.ProposedAction `json:"actions"`
	Next    Directive                `json:"next"`
	// Asks are questions for a person the job keeps working through (see
	// [Asker]). Unlike Actions they need no capability grant: asking is how a
	// job stays within its authority when the next step is a judgment call.
	Asks []shadway.Ask `json:"asks,omitempty"`
	// Working, when non-nil, replaces the task's [WorkingState] — the planner
	// updating its own scratchpad ("plan: accept A's quote unless B beats it by
	// Friday"). It is the only state layer the model writes, it is replaced
	// whole (no merge semantics to get wrong), and it carries no authority:
	// nothing reads it but the compiler and the humans debugging a run.
	Working *WorkingState `json:"working,omitempty"`
	// Update, when non-nil, is the planner's proposed change to the work plan
	// (its update_plan call). The loop validates it against runtime-measured
	// state before any of it applies; see applyPlanUpdate.
	Update *PlanUpdate `json:"update,omitempty"`

	// Inspect, when non-nil, is the inspect_evidence control tool: the plan asks
	// to read evidence text before deciding, and takes no actions this cycle. The
	// loop reads the spans, recompiles, and replans (see [InspectRequest]); a plan
	// that sets Inspect alongside Actions or a steering directive has its Inspect
	// ignored, since the two cannot both happen in one step.
	Inspect *InspectRequest `json:"inspect,omitempty"`

	// Truncated reports that the model stopped at its output budget, so the
	// planner refused to parse what may be a half-written plan: Actions and
	// Next are empty and must not be acted on. The loop decides whether to ask
	// again with a wider budget (see Config.PlanRetries).
	Truncated bool `json:"truncated,omitempty"`
	// InvalidResponse preserves a completed, consumed call whose control output
	// could not be parsed. No proposals or directives from it may execute.
	InvalidResponse bool `json:"invalid_response,omitempty"`
	// Inference is the planner's account of the model call that produced this
	// plan (or this truncation), recorded by the loop as its own event. Nil
	// from a planner that does not meter.
	Inference *shadway.InferenceUsage `json:"inference,omitempty"`
}

// Signal is an external message delivered to a paused or awaiting task — most
// often a human's approval, carrying any data the task needs (for example an
// entered one-time code). It must be free of long-lived secrets beyond what the
// immediate action requires, as DBOS persists it.
type Signal struct {
	Approved bool           `json:"approved"`
	Data     map[string]any `json:"data,omitempty"`
	Note     string         `json:"note,omitempty"`
	// InputRef is an opaque, single-use reference to ephemeral human input held
	// outside the durable workflow. It may be forwarded only to the authorized
	// execution step; it must never enter planner context or the ledger.
	InputRef string `json:"input_ref,omitempty"`
	// ActionDigest binds a hosted human decision to the exact original action.
	// Custom runtimes may omit it for compatibility; hosted Shadway always sets
	// and verifies it before upgrading a pause to Allow.
	ActionDigest string `json:"action_digest,omitempty"`
	// ProtectedDisclosures are authorization references issued by the protected
	// broker after a person approves pending disclosures. They contain no values.
	ProtectedDisclosures []shadway.ProtectedDisclosure `json:"protected_disclosures,omitempty"`
}

// Outcome is the terminal result of a task run.
type Outcome struct {
	Status  Status `json:"status"`
	Summary string `json:"summary,omitempty"`
}

// --- Injected ports -----------------------------------------------------------

// Planner is the model: it turns an assembled prompt into a [Plan]. It proposes
// only; it neither executes actions nor sees credentials.
type Planner interface {
	Plan(ctx context.Context, p shadway.Prompt) (Plan, error)
}

// Store is the task and state repository the loop needs. The application backs it
// (typically with the same Postgres the scheduler uses).
type Store interface {
	LoadTask(ctx context.Context, taskID string) (Task, error)
	LoadState(ctx context.Context, taskID string) (State, error)
	// SaveState is a replacement/upsert projection keyed by taskID. Repeating the
	// same call MUST NOT append or otherwise create a second logical state write.
	SaveState(ctx context.Context, taskID string, s State) error
}

// Executor runs an authorized action against its channel. *channel.Proxy
// satisfies it; the interface exists so the loop can be tested without a live
// channel and so the proxy's credential interlock is the only path to execution.
// The outcome carries both the transport result and, when the binding's
// reconciliation ran, the observation of what actually happened.
type Executor interface {
	Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error)
}

// ProposalCompiler turns an untrusted model proposal into an executable
// [shadway.Action]: it resolves the tool the proposal named, validates its
// params against that tool's registered schema, and stamps backend-owned
// metadata (effect, audience, labels, consequence). A proposal that names an
// unknown tool or carries the wrong params for its tool is refused with a
// [*ProposalError]; it never becomes an action. Implementations derive
// everything from registered capability metadata and durable value references,
// and never trust model-supplied labels.
//
// Nil preserves the legacy literal path: with no registered vocabulary to
// validate against, a named proposal passes through carrying only what the model
// supplied. Even then a nameless or unparseable proposal is refused — that check
// needs no schema.
type ProposalCompiler interface {
	Compile(ctx context.Context, task Task, state State, proposal shadway.ProposedAction) (shadway.Action, error)
}

// ContinuationDeriver decides what open wait, if any, an executed action creates
// — a sent email's reply, a placed call's callback. It returns the continuation
// shape (kind, capability, correlation key, recipient, outbound message id)
// without an id, timestamp, or status: the loop assigns those deterministically.
// Nil for an action that opens no wait. Nil-wired preserves the legacy behavior
// where any received signal wakes an awaiting task.
type ContinuationDeriver interface {
	Derive(action shadway.Action, result shadway.Result) []Continuation
}

// ProposalRejectionReason is why a proposal could not become an action.
type ProposalRejectionReason string

const (
	// RejectUnknownTool is a proposal naming no tool, or a tool the task was not
	// granted.
	RejectUnknownTool ProposalRejectionReason = "unknown_tool"
	// RejectSchemaMismatch is a proposal whose params do not fit the tool's
	// schema — a missing required field, a wrong type, or an undeclared key.
	RejectSchemaMismatch ProposalRejectionReason = "schema_mismatch"
	// RejectUnparseable is a proposal whose arguments the model emitted could not
	// be decoded at all.
	RejectUnparseable ProposalRejectionReason = "unparseable"
	// RejectProtectedDisclosure is a proposal that would disclose a protected value
	// the runtime cannot authorize: the alias names no value the task holds, its
	// kind does not match the param, or policy denies the proposed destination.
	// Missing standing consent takes the separate pending-disclosure pause path.
	RejectProtectedDisclosure ProposalRejectionReason = "protected_disclosure_unauthorized"
	// RejectRepeatBlocked means the proposal repeats an attempt that already
	// failed for a reason a retry cannot fix (see [Attempt]).
	RejectRepeatBlocked ProposalRejectionReason = "repeat_blocked"
	// RejectDuplicateWrite means the proposal is a write identical, param for
	// param, to one this job already made and that went through (see
	// [WriteRecord]).
	RejectDuplicateWrite ProposalRejectionReason = "duplicate_write"
)

// ProposalError is a compiler's refusal of a proposal. It carries the raw
// proposal and the machine reason so the loop can ledger an action.rejected
// entry and the planner can see, next turn, exactly what it got wrong. Matched
// with errors.As.
type ProposalError struct {
	Proposal shadway.ProposedAction
	Reason   ProposalRejectionReason
	// Fields names the offending params on a schema mismatch, sorted. Empty
	// otherwise.
	Fields []string
}

func (e *ProposalError) Error() string {
	if len(e.Fields) > 0 {
		return fmt.Sprintf("proposal %q rejected: %s (%s)", e.Proposal.Name, e.Reason, strings.Join(e.Fields, ", "))
	}
	return fmt.Sprintf("proposal %q rejected: %s", e.Proposal.Name, e.Reason)
}

// AuthorityIssuer turns a verified mandate into a signed delegation for the
// channel that will receive an action. Hosted Shadway wires this by default.
type AuthorityIssuer interface {
	Issue(ctx context.Context, task Task, action shadway.Action) (shadway.Authority, error)
}

// ProtectedInventory sources a task's protected inventory: the masked,
// model-safe handles for the protected values the task's principal holds. The
// loop stages the result into [State] before the pure compiler renders it, so the
// model reasons over aliases and never sees a value. It is a runtime port — the
// hosted runtime binds the isolated protected store to it; an embedder with no
// protected-data plane leaves it nil and the inventory stays empty.
type ProtectedInventory interface {
	// Inventory returns the values principalID may name in this task, each as a
	// stable task-scoped alias with masked metadata. It resolves the principal's
	// subjects and mints a handle per value; it discloses nothing. The handle
	// means nothing outside the task, which is why taskID scopes the call.
	Inventory(ctx context.Context, taskID, principalID string) ([]ProtectedRef, error)
}

// ProtectedRef is one masked, model-safe entry in a task's protected inventory: a
// handle the model may name, what kind of value it is, how far the model may ever
// see it, and when it was last verified. It carries no value and no projection of
// one, so it is safe to render into a prompt and to persist in a checkpoint. The
// disclosure path resolves the handle back to a value out of band; nothing here
// does. Kind and Exposure are plain strings so this state type stays decoupled
// from the protected-data vocabulary's evolution.
type ProtectedRef struct {
	Alias      string    `json:"alias"`
	Kind       string    `json:"kind"`
	Exposure   string    `json:"exposure"`
	VerifiedAt time.Time `json:"verified_at,omitzero"`
}

// Recorder appends an [Event] to the durable audit/billing record. The
// application implements it, typically over the ledger package.
type Recorder interface {
	// Record appends e at most once for its non-empty (taskID, e.ID) identity.
	// Implementations MUST enforce uniqueness durably; checking in memory is not
	// sufficient across process crashes or concurrent workflow recovery. A retry
	// with identical content is a success; conflicting content for an existing
	// identity MUST NOT replace the original audit event and may return a
	// conflict error.
	Record(ctx context.Context, taskID string, e Event) error
}

// Controller is consulted at the top of every wake for out-of-band commands
// that steer a running task: a request to pause it or to cancel it. Reading the
// command only between wakes — never mid-action — is what makes it safe: the
// loop stops at a durable boundary it can resume from, instead of racing an
// in-flight step. It is an OPTIONAL port; a nil Controller means "no external
// control", exactly the behavior before this seam existed.
type Controller interface {
	// Check reports any pending command for the task. It runs inside a DBOS step,
	// so its result is recorded and replayed like any other; an implementation
	// MUST therefore be idempotent and free of side effects beyond reading its own
	// control state.
	Check(ctx context.Context, taskID string) (Control, error)
}

// Control is a [Controller]'s verdict for one wake. The zero value commands
// nothing, so a Controller with nothing pending lets the task run on.
type Control struct {
	// PauseRequested stops the run at this boundary and ends it as StatusPaused —
	// resumable, exactly like an approval that timed out. The task has reached no
	// terminal business state; a later resume begins a fresh run.
	PauseRequested bool
	// StopOperations requests durable cancellation of external operations before
	// a requested pause. Policies that revoke execution access use this instead
	// of leaving sessions running while the mandate remains resumable.
	StopOperations bool
	// Canceled ends the run as StatusCanceled — terminal. The task will not run
	// again. A cancel outranks a pause requested in the same breath.
	Canceled bool
}

// ApprovalObserver closes a hosted approval when its durable wait expires. It
// is optional so existing embedders keep their current workflow shape; hosted
// Shadway wires it to the same transactionally consistent approval store used
// by the Notifier.
type ApprovalObserver interface {
	ExpireApproval(ctx context.Context, notificationKey string, at time.Time) error
}

// Hosted approval states an [ApprovalRouteObserver] reports after applying a
// no-answer rule. A human answer can race the deadline; the state that won
// tells the loop whether to collect that answer instead.
const (
	ApprovalStatePending  = "pending"
	ApprovalStateApproved = "approved"
	ApprovalStateRejected = "rejected"
	ApprovalStateSkipped  = "skipped"
)

// ApprovalRouteObserver applies a routed approval's no-answer rule to the
// hosted request (see [shadway.ApprovalRoute.OnTimeout]). It is optional and
// is consulted only for a pause the mandate routes with a no-answer rule, so
// an unrouted pause keeps its exact workflow shape. An [ApprovalObserver] that
// does not implement it leaves routed pauses on the plain expire-and-pause
// path. Both methods run as durable steps and must be idempotent.
type ApprovalRouteObserver interface {
	// ExtendApproval moves a still-pending request's deadline to until and
	// returns the request's state afterwards.
	ExtendApproval(ctx context.Context, notificationKey string, until time.Time) (string, error)
	// SkipApproval closes a still-pending request as skipped at at and returns
	// the state that won: skipped, or the human answer that got there first.
	SkipApproval(ctx context.Context, notificationKey string, at time.Time) (string, error)
}

// EphemeralInputCleaner permanently removes encrypted one-shot input after the
// provider execution step has been durably checkpointed. Implementations must be
// idempotent because the cleanup step may be replayed after a crash.
type EphemeralInputCleaner interface {
	DeleteEphemeral(ctx context.Context, ref string) error
}

// WakeObserver is notified as a task's loop starts a wake, parks to wait, or
// finishes, so a control plane can project the run's live status — working,
// waiting, terminal — from the loop itself instead of inferring it from the
// audit trail. It is an OPTIONAL port; a nil WakeObserver is notified of
// nothing, exactly the behavior before this seam.
//
// It reports the planner-driven lifecycle only. A gateway-forced pause for human
// approval is surfaced by the [shadway.Notifier] that raises the approval, not
// here, so the two never race to describe the same moment.
type WakeObserver interface {
	// Observe reports one lifecycle transition. It runs inside a DBOS step, so it
	// is recorded and replayed like any other and MUST be idempotent.
	Observe(ctx context.Context, taskID string, ev WakeEvent) error
}

// WakeEventKind classifies a [WakeEvent].
type WakeEventKind string

const (
	// WakeStarted is emitted when a wake begins its work: the task is running.
	WakeStarted WakeEventKind = "started"
	// WakeParked is emitted when the loop begins a durable wait; [WakeEvent.Park]
	// says what it is waiting for.
	WakeParked WakeEventKind = "parked"
	// WakeFinished is emitted when the run reaches a terminal outcome;
	// [WakeEvent.Status] carries which one.
	WakeFinished WakeEventKind = "finished"
	// WakeProgress reports the model's own progress note mid-run, without any
	// change of status: "checking your insurance network" while still working.
	// It is what lets a person watching a long task see what is happening
	// between the moments the run parks or finishes.
	WakeProgress WakeEventKind = "progress"
)

// ParkKind names what a parked loop is waiting for.
type ParkKind string

const (
	ParkSleep ParkKind = "sleep" // a timed sleep (DirectiveSleep)
	ParkAwait ParkKind = "await" // an external event (DirectiveAwait)
	ParkInput ParkKind = "input" // a human's input (DirectiveRequestInput)
	// ParkAdmission is a durable wait for a structural rate/quiet-hours window to
	// reopen, entered mid-action rather than on a directive: the loop is waiting out
	// a temporal denial and will re-admit the same action, never re-planning.
	ParkAdmission ParkKind = "admission"
)

// WakeEvent is one lifecycle transition reported to a [WakeObserver].
type WakeEvent struct {
	Kind WakeEventKind
	// Park is set only when Kind is WakeParked.
	Park ParkKind
	// Status is set only when Kind is WakeFinished.
	Status Status
	// Action and Result carry the executed action on a WakeProgress event, so the
	// observer can describe what actually happened ("Sent an email to X") from the
	// receipt rather than from anything the model said. Set only on WakeProgress,
	// and only for an action that ran.
	Action *shadway.Action
	Result *shadway.Result
	// Continuation carries the wait a park is bound to on a WakeParked/ParkAwait
	// event, so the observer can name who the run is waiting on ("a reply from X")
	// from the receipt rather than a model note. Nil for other parks.
	Continuation *Continuation
	// Summary is a RUNTIME-authored account of the run at this moment: the final
	// outcome on WakeFinished. It is never the model's prose — the model's own note
	// is private scratch state (see [Plan.Working]) and its terminal claim is
	// recorded to the ledger, but neither describes the world to the person. What
	// the run is waiting for (WakeParked) and what it just did (WakeProgress) are
	// derived by the observer from the park kind and the executed action, not
	// carried here.
	Summary string
}

// Deps are the injected collaborators of an [Agent]. The first six are
// required; the rest are optional seams with safe zero behavior.
type Deps struct {
	Planner  Planner
	Store    Store
	Executor Executor
	Recorder Recorder
	Notifier shadway.Notifier
	Clock    shadway.Clock

	// Compiler assembles each wake's prompt. Nil selects [DefaultCompiler]
	// (history replayed wholesale) — the pre-Phase-3 behavior, so existing
	// applications need not change. Supplying one is how an app owns its
	// context strategy without forking the loop; it MUST be pure (see
	// [ContextCompiler]).
	Compiler ContextCompiler

	// ContextRecorder, when non-nil, persists a [CompiledContext] per planning
	// step — "what the model knew when it decided". Nil skips recording.
	// Setting it changes the loop's step sequence: bump AppVersion when wiring
	// it into a deployment with in-flight tasks.
	ContextRecorder ContextRecorder

	// Controller, when non-nil, is consulted at the top of every wake for an
	// out-of-band pause or cancel command (see [Controller]). Nil disables
	// external control — the pre-seam behavior — so an in-flight task's replay is
	// unchanged until a deployment wires one in. Wiring one adds a wake-top step,
	// so the same AppVersion-bump rule applies.
	Controller Controller

	// WakeObserver, when non-nil, is notified as each wake starts, parks, or the
	// run finishes (see [WakeObserver]) — the signal a control plane projects the
	// task's live status from. Nil notifies nothing, the pre-seam behavior; wiring
	// one adds steps to the loop, so the AppVersion-bump rule applies.
	WakeObserver WakeObserver

	// ApprovalObserver, when non-nil, expires the durable approval record when a
	// gateway pause times out. Wiring it adds a step to that timeout branch and
	// therefore requires the normal workflow AppVersion bump.
	ApprovalObserver ApprovalObserver

	// EphemeralInputCleaner deletes an approved action's encrypted one-shot input
	// after its execution step is checkpointed. Hosted Shadway wires it whenever
	// approval input references can be issued. Wiring it adds a post-execution
	// cleanup step and therefore requires the normal workflow AppVersion bump.
	EphemeralInputCleaner EphemeralInputCleaner

	// ActionCompiler, when set, compiles each model proposal into an executable
	// action before gateway evaluation — resolving the tool, validating its
	// params, and stamping backend metadata. Hosted Shadway always wires it;
	// embedders using only trusted literal actions may leave it nil for the
	// legacy pass-through.
	ActionCompiler ProposalCompiler

	// ContinuationDeriver, when set, opens a causal wait from a successful action
	// (a sent email's reply). Nil preserves the legacy behavior where a
	// DirectiveAwait parks on any signal and any signal wakes it.
	ContinuationDeriver ContinuationDeriver

	// Asker records the questions a plan asks a person. Nil refuses them with
	// a note to the planner, so an embedder without people still runs.
	Asker Asker

	// Operations reads bounded snapshots of the task's open durable operations
	// for the compiler, and cancels them when the run ends. Nil is inert: a task
	// that never places an operation-mode action needs no reader, and an embedder
	// without the operation runtime keeps the legacy behavior. Wiring one adds a
	// per-wake snapshot step, so it ships with an AppVersion bump.
	Operations OperationReader

	// AuthorityIssuer signs an attenuable grant for autonomous providers. Nil
	// retains the legacy trusted-struct path for existing in-process embedders.
	AuthorityIssuer AuthorityIssuer

	// EpistemicReader loads the canonical epistemic record (issues, assertions,
	// evidence, needs) into a bounded working set and staging each wake.
	// EpistemicWriter commits a wake's staged records back. Both are optional
	// seams with empty zero behavior; the resolver (a later slice) is their only
	// caller. Wiring either adds a wake step, so it ships with an AppVersion bump.
	EpistemicReader EpistemicReader
	EpistemicWriter EpistemicWriter

	// EvidenceReader backs the inspect_evidence control tool: it resolves a
	// plan's [InspectRequest] to excerpts the next compile renders. Optional; a
	// nil reader makes inspect_evidence a no-op (the plan's Inspect is skipped and
	// the loop proceeds), the behavior before the seam existed. Wiring one adds a
	// wake step and ships with the same AppVersion bump as the resolver.
	EvidenceReader EvidenceReader

	// Verifier is the adversarial action check the requirements layer runs before
	// a high-consequence action executes (see [Verifier]). Optional: when an
	// action requires verification and no Verifier is wired, the requirements
	// layer fails closed and the action does not execute. Wiring one adds a step.
	Verifier Verifier

	// ProtectedInventory sources the task-scoped protected inventory each wake:
	// the masked, model-safe handles for the values the principal holds. Nil
	// leaves the inventory empty — the pre-seam behavior — so a deployment with no
	// protected-data plane is unchanged. Wiring one adds a wake step before the
	// compile, so it ships with an AppVersion bump.
	ProtectedInventory ProtectedInventory

	// The resolver's four ports (see resolver.go). The resolver runs only when
	// ResearchPlanner, Synthesizer, Retriever, and SourceCatalog are all wired
	// AND an EpistemicReader/Writer is present to load and commit its records; a
	// nil in any of them leaves the resolver off, exactly the behavior before
	// this seam. Wiring them adds resolver steps to the wake, so it ships with an
	// AppVersion bump.
	ResearchPlanner ResearchPlanner
	Synthesizer     Synthesizer
	Retriever       Retriever
	SourceCatalog   SourceCatalog

	// ResearchPlanCompiler and ResearchSynthesisCompiler assemble the two
	// resolver passes' prompts, the same way Compiler assembles the planner's.
	// Nil selects the built-in resolver compilers. Both MUST be pure (see
	// [ContextCompiler]).
	ResearchPlanCompiler      ResearchCompiler
	ResearchSynthesisCompiler ResearchCompiler
}

const (
	// DefaultPlanRetries is how many further model calls a wake may make after
	// a truncated one. Two doublings of the budget resolve almost every real
	// truncation; past that the prompt, not the budget, is the problem.
	DefaultPlanRetries = 2
	// DefaultPlanBackoff is the first sleep after a wake exhausts its planning
	// retries; it doubles per consecutive failure.
	DefaultPlanBackoff = time.Minute
	// DefaultMaxPlanFailures is how many consecutive wakes may fail to plan
	// before the run pauses for attention rather than sleeping again.
	DefaultMaxPlanFailures = 5
	// DefaultPlanTransientRetries is how many times the RESOLVER retries a
	// transient model-call failure inside its step. The planner no longer uses
	// this — it owns retry in its attempt loop, one durable call apiece (see
	// Config.MaxInferencesPerWake) — but the two-pass resolver still does.
	DefaultPlanTransientRetries = 4
	// DefaultMaxInferencesPerWake is the ceiling on physical planner calls one
	// wake may make — plan attempts, truncation retries, and transient-error
	// retries all draw from it. It is the circuit breaker on the malformed-response
	// storm: a wake that cannot get a usable completion in this many calls backs
	// off to a later wake instead of hammering the vendor.
	DefaultMaxInferencesPerWake = 4
	// DefaultInferenceRetryBackoff is the first sleep between two physical planner
	// calls when the first failed for a reason that may clear; it doubles per
	// retry up to a cap and yields to the vendor's Retry-After when given.
	DefaultInferenceRetryBackoff = time.Second
	// DefaultMaxInspectionsPerWake bounds inspect_evidence rounds per wake.
	// Three reads is enough to check a figure, a clause, and one cross-reference
	// before deciding; past that the plan should act on what it has.
	DefaultMaxInspectionsPerWake = 3
	// DefaultMaxNoProgressWakes is how many consecutive wakes may plan
	// successfully yet run no action and only continue — a spinning planner —
	// before the loop stops re-planning at full speed and backs off. It is the
	// breaker on the empty-turn / all-denied storm, distinct from a truncation or
	// vendor failure.
	DefaultMaxNoProgressWakes = 2
	// DefaultNoProgressBackoff is the first sleep after MaxNoProgressWakes empty
	// wakes. It is short on purpose: an empty wake is usually a model that
	// needed one more look, not a vendor outage, and the pause at
	// MaxPlanFailures still stops a real spin. It used to share PlanBackoff's
	// minute, which made a job sit silent for 2 to 8 minutes.
	DefaultNoProgressBackoff = 5 * time.Second
	// DefaultMaxOpenOperationsPerTask bounds concurrent durable operations per
	// task when Config leaves it unset. Four is enough for a task juggling a few
	// parallel calls or browser runs without letting a planner fan out
	// unboundedly.
	DefaultMaxOpenOperationsPerTask = 4
)

// Config tunes the loop's safety bounds.
type Config struct {
	// MaxWakes bounds loop iterations; <= 0 uses DefaultMaxWakes.
	MaxWakes int
	// ApprovalTimeout is the default durable wait for a human on Pause/Await;
	// <= 0 uses DefaultApprovalTimeout.
	ApprovalTimeout time.Duration
	// AdmissionWaitFloor is the shortest a platform-admission park sleeps before it
	// re-admits; <= 0 uses DefaultAdmissionWaitFloor. Tests set it small to keep a
	// deferral's durable wait short.
	AdmissionWaitFloor time.Duration
	// PlanRetries bounds the extra model calls a wake makes after a truncated
	// plan; 0 uses DefaultPlanRetries, < 0 disables retrying. Each attempt is
	// its own durable step and its own recorded inference.
	PlanRetries int
	// PlanBackoff is the sleep after a wake exhausts its planning retries,
	// doubling per consecutive failed wake; <= 0 uses DefaultPlanBackoff.
	PlanBackoff time.Duration
	// MaxPlanFailures is the consecutive failed-planning wakes after which the
	// run pauses (resumably) instead of backing off again; <= 0 uses
	// DefaultMaxPlanFailures.
	MaxPlanFailures int
	// PlanTransientRetries bounds in-step retries of a transient model-call
	// failure in the two-pass RESOLVER; 0 uses DefaultPlanTransientRetries, < 0
	// disables. The planner no longer uses it (see MaxInferencesPerWake).
	PlanTransientRetries int
	// MaxInferencesPerWake is the ceiling on physical planner calls in one wake —
	// the circuit breaker on a stuck planner. <= 0 uses
	// DefaultMaxInferencesPerWake. Every call is one durable step and one recorded
	// inference (completed or failed); when the ceiling is reached the wake backs
	// off and re-plans later rather than looping the vendor.
	MaxInferencesPerWake int
	// InferenceRetryBackoff is the base sleep between physical model calls when
	// one failed for a reason that may clear (a reset connection, a 5xx, a rate
	// limit); <= 0 uses DefaultInferenceRetryBackoff. It doubles per retry up to a
	// cap, and a vendor Retry-After hint overrides it. Failures a retry cannot fix
	// — no credits, a bad key, a rejected request — are never retried.
	InferenceRetryBackoff time.Duration

	// Resolver bounds the two-pass evidence resolver (see resolver.go). Every
	// field <= 0 takes its Default* below. They cap how hard one wake works to
	// close its information needs: rounds of plan→retrieve→synthesize, retrievals
	// per round and per wake, and the research spend allowed per wake and over
	// the mandate's life. They are safety bounds, not the model's to widen.
	MaxResolverRounds               int
	MaxRetrievalsPerRound           int
	MaxRetrievalsPerWake            int
	ResolverBudgetPerWakeNanoUSD    int64
	ResolverBudgetPerMandateNanoUSD int64

	// MaxInspectionsPerWake bounds how many inspect_evidence rounds one wake
	// runs before it must act or move on; <= 0 uses DefaultMaxInspectionsPerWake.
	// It stops a plan from looping on reads without ever deciding.
	MaxInspectionsPerWake int
	// MaxNoProgressWakes bounds consecutive wakes that plan but make no progress
	// (no action ran, and the wake only continues) before the loop backs off;
	// <= 0 uses DefaultMaxNoProgressWakes. A sustained run pauses the mandate at
	// MaxPlanFailures. It is the breaker on a spinning planner.
	MaxNoProgressWakes int
	// NoProgressBackoff is the first sleep once that breaker trips, doubling
	// per further empty wake; <= 0 uses DefaultNoProgressBackoff.
	NoProgressBackoff time.Duration

	// GuardMode decides whether the working-set guards (the stall governor, the
	// repeat block, the evidence-backed finish) run: off (the zero value), warn,
	// or enforce. In warn mode each guard records a loop note naming what it
	// would have done and tells the model, but changes nothing.
	GuardMode GuardMode
	// StallWarnAfter and StallPauseAfter are the planning wakes without task
	// progress before the governor warns the model, and before it stops to ask
	// the person; <= 0 uses the Default* values.
	StallWarnAfter  int
	StallPauseAfter int
	// StallAskAfter is when a stall stops to ask the person even in warn mode;
	// <= 0 uses DefaultStallAskAfter. A job may run for months, so the wake
	// limit no longer stops a model that keeps working without moving the
	// task; this does, well past where warn mode's notes should have caught
	// a false alarm.
	StallAskAfter int
	// MaxRejectedFinishes is how many refused finish claims a run gets before
	// the loop asks the person instead; <= 0 uses DefaultMaxRejectedFinishes.
	MaxRejectedFinishes int

	// MaxOpenOperationsPerTask bounds how many durable operations one task may
	// have open at once; <= 0 uses DefaultMaxOpenOperationsPerTask. It is a
	// runtime-owned fan-out cap, not the model's to widen: an operation-mode
	// action proposed while the task is already at the cap is denied
	// ("operations:limit") rather than placed. The mandate-scope cap is enforced
	// separately by the runtime.
	MaxOpenOperationsPerTask int
}

// Agent sequences the durable loop over its injected dependencies. Construct it
// with [New], register [Agent.Run] with the scheduler, and start one workflow per
// task.
type Agent struct {
	deps Deps
	cfg  Config
}

// New validates the dependencies and returns an Agent. Every dependency is
// required; a nil one is a programming error and fails here rather than at some
// step deep inside a running workflow.
func New(deps Deps, cfg Config) (*Agent, error) {
	switch {
	case deps.Planner == nil:
		return nil, fmt.Errorf("agent: Planner is required")
	case deps.Store == nil:
		return nil, fmt.Errorf("agent: Store is required")
	case deps.Executor == nil:
		return nil, fmt.Errorf("agent: Executor is required")
	case deps.Recorder == nil:
		return nil, fmt.Errorf("agent: Recorder is required")
	case deps.Notifier == nil:
		return nil, fmt.Errorf("agent: Notifier is required")
	case deps.Clock == nil:
		return nil, fmt.Errorf("agent: Clock is required")
	}
	if deps.Compiler == nil {
		deps.Compiler = DefaultCompiler{}
	}
	if deps.ResearchPlanCompiler == nil {
		deps.ResearchPlanCompiler = defaultResearchPlanCompiler{}
	}
	if deps.ResearchSynthesisCompiler == nil {
		deps.ResearchSynthesisCompiler = defaultResearchSynthesisCompiler{}
	}
	if cfg.MaxWakes <= 0 {
		cfg.MaxWakes = DefaultMaxWakes
	}
	if cfg.MaxOpenOperationsPerTask <= 0 {
		cfg.MaxOpenOperationsPerTask = DefaultMaxOpenOperationsPerTask
	}
	if cfg.ApprovalTimeout <= 0 {
		cfg.ApprovalTimeout = DefaultApprovalTimeout
	}
	if cfg.AdmissionWaitFloor <= 0 {
		cfg.AdmissionWaitFloor = DefaultAdmissionWaitFloor
	}
	switch {
	case cfg.PlanRetries == 0:
		cfg.PlanRetries = DefaultPlanRetries
	case cfg.PlanRetries < 0:
		cfg.PlanRetries = 0
	}
	if cfg.PlanBackoff <= 0 {
		cfg.PlanBackoff = DefaultPlanBackoff
	}
	if cfg.NoProgressBackoff <= 0 {
		cfg.NoProgressBackoff = DefaultNoProgressBackoff
	}
	if cfg.MaxPlanFailures <= 0 {
		cfg.MaxPlanFailures = DefaultMaxPlanFailures
	}
	switch {
	case cfg.PlanTransientRetries == 0:
		cfg.PlanTransientRetries = DefaultPlanTransientRetries
	case cfg.PlanTransientRetries < 0:
		cfg.PlanTransientRetries = 0
	}
	if cfg.MaxInferencesPerWake <= 0 {
		cfg.MaxInferencesPerWake = DefaultMaxInferencesPerWake
	}
	if cfg.InferenceRetryBackoff <= 0 {
		cfg.InferenceRetryBackoff = DefaultInferenceRetryBackoff
	}
	if cfg.MaxResolverRounds <= 0 {
		cfg.MaxResolverRounds = DefaultMaxResolverRounds
	}
	if cfg.MaxRetrievalsPerRound <= 0 {
		cfg.MaxRetrievalsPerRound = DefaultMaxRetrievalsPerRound
	}
	if cfg.MaxRetrievalsPerWake <= 0 {
		cfg.MaxRetrievalsPerWake = DefaultMaxRetrievalsPerWake
	}
	if cfg.ResolverBudgetPerWakeNanoUSD <= 0 {
		cfg.ResolverBudgetPerWakeNanoUSD = DefaultResolverBudgetPerWakeNanoUSD
	}
	// ResolverBudgetPerMandateNanoUSD has no default: zero means "no
	// mandate-lifetime research ceiling beyond the per-wake one", which a
	// deployment opts into explicitly.
	if cfg.MaxInspectionsPerWake <= 0 {
		cfg.MaxInspectionsPerWake = DefaultMaxInspectionsPerWake
	}
	if cfg.MaxNoProgressWakes <= 0 {
		cfg.MaxNoProgressWakes = DefaultMaxNoProgressWakes
	}
	if cfg.StallWarnAfter <= 0 {
		cfg.StallWarnAfter = DefaultStallWarnAfter
	}
	if cfg.StallPauseAfter <= 0 {
		cfg.StallPauseAfter = DefaultStallPauseAfter
	}
	if cfg.StallAskAfter <= 0 {
		cfg.StallAskAfter = DefaultStallAskAfter
	}
	if cfg.MaxRejectedFinishes <= 0 {
		cfg.MaxRejectedFinishes = DefaultMaxRejectedFinishes
	}
	return &Agent{deps: deps, cfg: cfg}, nil
}

// Run is the durable task workflow. Register it with the scheduler and start it
// with the task ID as the workflow ID (see the package doc). It returns the
// terminal [Outcome]; a returned error means the loop could not make progress
// (an infrastructure failure), not that a task was denied — denials are normal
// outcomes recorded in the task's history.
func (a *Agent) Run(ctx dbos.Context, taskID string) (Outcome, error) {
	state, err := dbos.RunAsStep(ctx, func(c context.Context) (State, error) {
		return a.deps.Store.LoadState(c, taskID)
	})
	if err != nil {
		return Outcome{}, fmt.Errorf("agent: load state %s: %w", taskID, err)
	}
	state.Status = StatusRunning

	// trigger is why the CURRENT wake is happening. It starts as the initial
	// wake and is replaced each iteration by applyDirective's account of what
	// ended the previous one — a pure function of recorded step results, so it
	// is identical under replay.
	trigger := Trigger{Kind: TriggerInitial}

	// A resumed or reopened run carries its predecessor's state, so wakes number
	// on from the last one it recorded. The working set orders attempts, closures,
	// and progress by wake: restarting at zero would make a reopened run's new
	// steps look older than the failures they follow.
	base := nextWake(&state)
	if state.PendingWake != nil {
		sig := *state.PendingWake
		state.PendingWake = nil
		ev := Event{
			ID:   eventOperationID(taskID, base, "pending_wake"),
			Wake: base,
			Kind: EventLoopNote,
			Loop: &ledger.LoopEvent{Code: "await_signal", Detail: describeSignal(sig)},
			Note: describeSignal(sig),
		}
		if err := a.recordAndSave(ctx, taskID, &state, ev); err != nil {
			return Outcome{}, err
		}
		trigger = Trigger{Kind: TriggerEvent, Signal: &sig}
	}

wakes:
	for i := range a.cfg.MaxWakes {
		wake := base + i
		trigger.Wake = wake

		// Reload the task every wake so an authority amendment signed between wakes
		// binds on the next one. The task — its mandate and grants — is the loop's
		// authority input; loading it once would freeze it for the life of the run,
		// yet a delegated mandate must be able to change (tightened, extended,
		// revoked) while its work is still in flight. Reading inside a step keeps
		// each wake's view deterministic under replay, and a run whose task never
		// changes sees the identical task every wake — the behavior before this seam.
		task, err := dbos.RunAsStep(ctx, func(c context.Context) (Task, error) {
			return a.deps.Store.LoadTask(c, taskID)
		})
		if err != nil {
			return Outcome{}, fmt.Errorf("agent: load task %s (wake %d): %w", taskID, wake, err)
		}
		noteConfigurationChange(&state, task)

		// One clock reading per wake, captured in a step so it is deterministic on
		// replay and shared by the expiry check and the gateway.
		now, err := dbos.RunAsStep(ctx, func(context.Context) (time.Time, error) {
			return a.deps.Clock.Now(), nil
		})
		if err != nil {
			return Outcome{}, fmt.Errorf("agent: read clock: %w", err)
		}

		// Out-of-band control: an operator may pause or cancel a running task
		// between wakes. Reading the command inside a step keeps the decision on
		// the replayable path and lets it take effect at this durable boundary
		// rather than racing an in-flight action. Explicit commands are honored
		// before the ambient expiry check below: a cancel is terminal, a pause
		// stops the run resumably, and a cancel wins over a simultaneous pause.
		if a.deps.Controller != nil {
			ctrl, err := dbos.RunAsStep(ctx, func(c context.Context) (Control, error) {
				return a.deps.Controller.Check(c, taskID)
			})
			if err != nil {
				return Outcome{}, fmt.Errorf("agent: check control (wake %d): %w", wake, err)
			}
			switch {
			case ctrl.Canceled:
				return a.finish(ctx, taskID, &state, StatusCanceled, "canceled by request")
			case ctrl.PauseRequested:
				if ctrl.StopOperations && a.deps.Operations != nil {
					if err := voidStep(ctx, func(c context.Context) error {
						return a.deps.Operations.CancelAll(c, taskID, "execution policy pause")
					}); err != nil {
						return Outcome{}, fmt.Errorf("agent: stop operations for policy pause: %w", err)
					}
					return a.finish(ctx, taskID, &state, StatusPaused, "paused by execution policy")
				}
				return a.finish(ctx, taskID, &state, StatusPaused, "paused by request")
			}
		}

		if task.Mandate.Expired(now) {
			return a.finish(ctx, taskID, &state, StatusExpired, "mandate expired")
		}
		trigger.At = now

		// The wake is past its control and expiry gates and is about to do work:
		// the task is running. Reported here, after the gates, so a wake that ends
		// at one of them (canceled, expired) never claims to have started working.
		if err := a.observe(ctx, taskID, WakeEvent{Kind: WakeStarted}); err != nil {
			return Outcome{}, err
		}

		// History staged by last wake's inspect was read then; a new wake starts
		// from the working set, not from last wake's re-reads.
		state.Staging.Inspected = nil

		// The evidence resolver runs before the planner sees the case: it closes
		// open information needs against the mandate's granted sources, so the
		// brief the planner reads is grounded in what was actually retrieved this
		// wake. It is off unless every resolver port is wired; then it loads the
		// working set, runs its rounds, and leaves the refreshed staging in state
		// for the compiler. When only the reader is wired (no resolver), the case
		// brief still renders from the canonical record.
		if err := a.runResolver(ctx, task, &state, wake); err != nil {
			return Outcome{}, err
		}
		if err := a.loadEpistemic(ctx, &state, taskID); err != nil {
			return Outcome{}, err
		}
		// Stage the task's protected inventory so the compiler can show the model
		// which values it may name by alias. Masked references only; disclosure is
		// a separate, individually governed action.
		if err := a.stageProtectedInventory(ctx, task, &state); err != nil {
			return Outcome{}, err
		}

		// Stage a bounded snapshot of every open operation so the compiler can show
		// the planner what is still in flight without replaying any operation's own
		// event stream. This is the parent's only read of live operation state.
		if err := a.loadOperationSnapshots(ctx, &state, wake); err != nil {
			return Outcome{}, err
		}

		// Compile in the body (pure, replay-safe by the ContextCompiler
		// contract); record what the model is about to see, when a recorder is
		// wired, so "why did it decide that" is answerable later from the actual
		// prompt rather than a reconstruction.
		prompt, err := a.compileAndRecord(ctx, task, &state, trigger, contextOperationID(taskID, wake), wake, now)
		if err != nil {
			return Outcome{}, err
		}

		// One model-call budget for the whole wake — the plan and any inspect
		// replans share it, so a wake cannot exceed its ceiling by spreading calls
		// across inspect rounds.
		budget := &wakeBudget{}
		plan, stop, err := a.plan(ctx, task, &state, prompt, wake, budget)
		if err != nil {
			return Outcome{}, err
		}
		if stop != nil {
			return *stop, nil
		}

		// inspect_evidence control loop: a plan may ask to read evidence text
		// before committing to actions. Honor up to MaxInspectionsPerWake such
		// requests — each stages the excerpts, recompiles the brief, and replans —
		// so the model decides on the strength of what it actually read. A request
		// that cannot be honored (no reader, mixed with actions, malformed, or over
		// the per-wake bound) is skipped and the loop proceeds with the plan as-is.
		for round := 0; plan.Inspect != nil; round++ {
			proceed, err := a.inspect(ctx, task, &state, plan, wake, round)
			if err != nil {
				return Outcome{}, err
			}
			if !proceed {
				break
			}
			prompt, err = a.compileAndRecord(ctx, task, &state, trigger, inspectContextOperationID(taskID, wake, round), wake, now)
			if err != nil {
				return Outcome{}, err
			}
			plan, stop, err = a.plan(ctx, task, &state, prompt, wake, budget)
			if err != nil {
				return Outcome{}, err
			}
			if stop != nil {
				return *stop, nil
			}
		}
		// The runtime's notices were shown on this wake's prompt; they are spent.
		// Whatever the plan update, preflight, or governor refuse below becomes
		// the next wake's notices.
		state.Progress.Notices = nil
		planMoved := false
		if plan.Update != nil {
			// Applied before preflight so the actions this plan proposes are
			// attributed to the item the plan just made active.
			before := planShape(state.Plan)
			applyPlanUpdate(&state, *plan.Update, wake, now)
			planMoved = planShape(state.Plan) != before
		}
		if plan.Working != nil {
			// The model's scratchpad update: replaced whole, persisted with the next
			// state save, and read back to the model next turn. It is PRIVATE — the
			// person never sees it. Progress the person sees is derived from actions
			// that actually executed (see the WakeProgress emitted in act), never
			// from what the model narrates here; that separation is the whole point
			// of the world-state fix.
			state.Working = *plan.Working
		}

		// Preflight: compile every proposal to an executable action before any
		// effect runs. A model's tool-call list is not evidence that its calls are
		// independent — cancel-then-rebook, where the rebook is malformed, must not
		// execute the cancel alone — so a single invalid proposal rejects the whole
		// turn: nothing executes, and the wake re-plans with the rejections in view.
		actions, accepted, err := a.preflight(ctx, task, &state, plan.Actions, wake)
		if err != nil {
			return Outcome{}, err
		}
		if !accepted {
			plan.Next = Directive{Kind: DirectiveContinue}
		}

		inputRef := ""
		if trigger.Signal != nil {
			inputRef = trigger.Signal.InputRef
		}
		anyBlocked := false
		anyExecuted := false
		for i, action := range actions {
			fresh, err := dbos.RunAsStep(ctx, func(c context.Context) (Task, error) {
				return a.deps.Store.LoadTask(c, taskID)
			})
			if err != nil {
				return Outcome{}, fmt.Errorf("agent: reload task before action: %w", err)
			}
			if configurationChanged(fresh, task) {
				// A plan inferred under an older configuration is not reinterpreted
				// under a newer one. Start another wake with the accepted version.
				continue wakes
			}
			actionAt, err := a.clockNow(ctx)
			if err != nil {
				return Outcome{}, fmt.Errorf("agent: read action clock: %w", err)
			}
			terminal, err := a.act(ctx, task, &state, action, actionAt, wake, i, inputRef, &anyBlocked, &anyExecuted)
			if errors.Is(err, errConfigurationChanged) {
				continue wakes
			}
			if err != nil {
				return Outcome{}, err
			}
			if terminal != nil {
				return *terminal, nil
			}
			// Human input is one-shot and belongs to the action retried immediately
			// after the request. The execution boundary deletes it after use.
			inputRef = ""
		}

		// A model may finish or park without taking an action. Those decisions
		// also belong to the configuration it saw, not an amendment accepted
		// while it was planning or executing the last action.
		fresh, err := dbos.RunAsStep(ctx, func(c context.Context) (Task, error) {
			return a.deps.Store.LoadTask(c, taskID)
		})
		if err != nil {
			return Outcome{}, fmt.Errorf("agent: reload task before continuation: %w", err)
		}
		if configurationChanged(fresh, task) {
			continue wakes
		}

		// Questions go out after the turn's actions and before any wait, so a
		// turn can ask and then wait on that answer. A rejected turn asks
		// nothing, like it executes nothing; the model re-plans with both.
		if accepted && len(plan.Asks) > 0 {
			asked, err := a.ask(ctx, task, &state, plan.Asks, wake)
			if err != nil {
				return Outcome{}, err
			}
			if asked > 0 {
				anyExecuted = true
			}
		}

		// A wait must bind to a real continuation an executed action opened. Refuse
		// it — and re-plan instead of parking — when an action this wake was blocked
		// (the reply it would wait for was never set in motion), when nothing is open
		// to wait on, or when several are open and the model named none (ambiguous).
		// This replaces the interim await guard and is the durable form of "you
		// cannot wait for a reply you never sent".
		//
		// With no ContinuationDeriver wired (an embedder that does not model
		// continuations) only the blocked guard applies, preserving the legacy
		// behavior where a wait parks on any signal.
		if plan.Next.Kind == DirectiveAwait {
			var refuse bool
			if a.deps.ContinuationDeriver == nil {
				refuse = anyBlocked
			} else {
				bound, ok := bindContinuations(&state, plan.Next.ContinuationIDs, anyBlocked)
				refuse = !ok
				if ok {
					state.ParkedOn = bound
				}
			}
			if refuse {
				if err := a.recordAwaitRefused(ctx, task, &state, wake, anyBlocked); err != nil {
					return Outcome{}, err
				}
				plan.Next = Directive{Kind: DirectiveContinue}
			}
		}

		// No-progress circuit breaker: a wake that ran no action and only decided
		// to continue has spun (an empty turn, or one whose every proposal was
		// rejected or denied). Count the run of them; a sustained run backs off and
		// then pauses, instead of re-planning at full speed forever — the empty-turn
		// half of the storm the postmortem caught.
		// A wake that only laid out or re-shaped the plan did work the next wake
		// builds on; only a wake that changed nothing counts toward the breaker.
		if !anyExecuted && !planMoved && plan.Next.Kind == DirectiveContinue {
			state.NoProgressWakes++
			if state.NoProgressWakes >= a.cfg.MaxNoProgressWakes {
				stop, err := a.noProgress(ctx, task, &state, wake)
				if err != nil {
					return Outcome{}, err
				}
				if stop != nil {
					return *stop, nil
				}
				trigger = Trigger{Kind: TriggerTimer}
				continue
			}
		} else {
			state.NoProgressWakes = 0
		}

		// Planner-level stall governor: task state, not activity, is progress.
		verdict := assessProgress(&state, plan.Next.Kind, wake, trigger.Kind == TriggerInput, a.cfg.StallWarnAfter, a.cfg.StallPauseAfter)
		if a.cfg.GuardMode == GuardOff {
			verdict = stallNone
		}
		switch verdict {
		case stallWarn:
			diag := stallDiagnostic(state)
			state.Progress.notice("stalled: %s. Change approach: split or drop the item, try a different route, or ask the person with request_input.", diag)
			if err := a.recordGuardNote(ctx, task.ID, &state, wake, "stall_warn", diag); err != nil {
				return Outcome{}, err
			}
		case stallPause:
			diag := stallDiagnostic(state)
			if a.cfg.GuardMode == GuardEnforce || state.Progress.StallWakes >= a.cfg.StallAskAfter {
				if err := a.recordGuardNote(ctx, task.ID, &state, wake, "stall_pause", diag); err != nil {
					return Outcome{}, err
				}
				state.Progress.StallWakes = 0
				plan.Next = Directive{Kind: DirectiveRequestInput, Input: &InputRequest{
					Prompt: "I'm stuck: " + diag + ". How should I proceed?",
				}}
				break
			}
			state.Progress.notice("stalled: %s. Change approach or ask the person with request_input.", diag)
			if err := a.recordGuardNote(ctx, task.ID, &state, wake, "stall_would_pause", diag); err != nil {
				return Outcome{}, err
			}
		}

		stop, next, err := a.applyDirective(ctx, task, &state, plan.Next, wake)
		if err != nil {
			return Outcome{}, err
		}
		if stop != nil {
			return *stop, nil
		}
		trigger = next
	}

	return a.finish(ctx, taskID, &state, StatusFailed,
		fmt.Sprintf("reached the %d-wake limit without completing", a.cfg.MaxWakes))
}

// wakeBudget counts the physical model calls a single wake has made, so the plan
// and any inspect replans share one ceiling. It is created per wake and never
// outlives it.
type wakeBudget struct{ inferences int }

// plan obtains a plan from the model. The invariant it upholds is one physical
// model call = one durable step = one recorded inference (completed or failed):
// there are no hidden in-step retries, so the ledger accounts for every call and
// the per-wake budget means what it says. The loop owns retry — a truncated
// completion is asked again with a wider budget (up to Config.PlanRetries), and a
// failure that may clear (a reset, a 5xx, a rate limit) is retried after a
// backoff — all bounded by Config.MaxInferencesPerWake, the circuit breaker on a
// stuck planner.
//
// Exhausting the budget or the truncation retries is not a mandate failure: the
// wake backs off and re-plans later (a sustained run of such wakes parks the run
// as resumable StatusPaused). A failure a retry cannot fix — no credits, a bad
// key, a rejected request — pauses at once, with a runtime-authored reason; the
// vendor's own message rides only the inference.failed ledger entry, never the
// user-facing summary.
func (a *Agent) plan(ctx dbos.Context, task Task, state *State, prompt shadway.Prompt, wake int, budget *wakeBudget) (Plan, *Outcome, error) {
	truncations := 0
	for {
		if budget.inferences >= a.cfg.MaxInferencesPerWake {
			return a.planWakeFailed(ctx, task, state, wake, "plan_budget_exhausted",
				fmt.Sprintf("wake reached its %d-call model budget without a usable plan", a.cfg.MaxInferencesPerWake))
		}
		call := budget.inferences

		// A fresh Meta per call: the compiled prompt was already recorded, and a
		// shared map mutated across calls would make that record lie.
		attemptPrompt := prompt
		attemptPrompt.Meta = make(map[string]string, len(prompt.Meta)+1)
		for k, v := range prompt.Meta {
			attemptPrompt.Meta[k] = v
		}
		attemptPrompt.Meta[shadway.MetaPlanAttempt] = fmt.Sprint(call)

		// One physical call, one durable step, no in-step retries: a retry hidden
		// inside a step would under-count the ledger and make the budget a fiction.
		p, err := dbos.RunAsStep(ctx, func(c context.Context) (Plan, error) {
			return a.deps.Planner.Plan(c, attemptPrompt)
		}, dbos.WithStepName("plan"), dbos.WithStepMaxRetries(0))
		budget.inferences++

		if err != nil {
			var ie *shadway.InferenceError
			if !errors.As(err, &ie) {
				// Not a classified vendor fault (a cancellation, a bug in the tool
				// source): infrastructure, not the model. Fail as before.
				return Plan{}, nil, fmt.Errorf("agent: plan (wake %d, call %d): %w", wake, call, err)
			}
			if e := a.recordInferenceFailure(ctx, task, state, wake, call, ie); e != nil {
				return Plan{}, nil, e
			}
			if !ie.Class.Retriable() {
				return a.planFailed(ctx, task, state, wake, ie)
			}
			if budget.inferences >= a.cfg.MaxInferencesPerWake {
				return a.planWakeFailed(ctx, task, state, wake, "plan_unavailable",
					fmt.Sprintf("model call kept failing (%s); backing off", ie.Class))
			}
			if _, e := dbos.Sleep(ctx, inferenceRetryBackoff(a.cfg.InferenceRetryBackoff, ie.RetryAfter, call)); e != nil {
				return Plan{}, nil, fmt.Errorf("agent: inference retry backoff: %w", e)
			}
			continue
		}

		if p.Inference != nil {
			usage := *p.Inference
			usage.Attempt = call
			ev := Event{ID: inferenceOperationID(task.ID, wake, call), Kind: EventInferenceCompleted, Wake: wake, Inference: &usage}
			// The ledger keeps the model's prose for audit; the replay state does
			// not — it is checkpointed on every save and rendered into future
			// prompts, and the model's own words belong in neither.
			remembered := ev
			remembered.Inference = usage.WithoutProse()
			if err := a.recordAndRemember(ctx, task.ID, state, ev, remembered); err != nil {
				return Plan{}, nil, err
			}
		}
		if p.InvalidResponse {
			if budget.inferences >= a.cfg.MaxInferencesPerWake {
				return a.planWakeFailed(ctx, task, state, wake, "plan_unavailable",
					"model returned invalid control arguments; backing off")
			}
			if _, err := dbos.Sleep(ctx, inferenceRetryBackoff(a.cfg.InferenceRetryBackoff, 0, call)); err != nil {
				return Plan{}, nil, fmt.Errorf("agent: invalid response retry backoff: %w", err)
			}
			continue
		}
		if !p.Truncated {
			state.PlanFailures = 0
			return p, nil, nil
		}
		truncations++
		if truncations > a.cfg.PlanRetries {
			return a.planWakeFailed(ctx, task, state, wake, "plan_truncated",
				fmt.Sprintf("planning truncated at the output budget on %d attempt(s)", truncations))
		}
	}
}

// recordInferenceFailure ledgers one physical model call that did not return a
// usable completion. The vendor's own message is kept here — for an operator —
// and never surfaces to the user.
func (a *Agent) recordInferenceFailure(ctx dbos.Context, task Task, state *State, wake, call int, ie *shadway.InferenceError) error {
	ev := Event{
		ID:   inferenceOperationID(task.ID, wake, call),
		Kind: EventInferenceFailed,
		Wake: wake,
		InferenceFailure: &ledger.InferenceFailure{
			Class:    string(ie.Class),
			Attempt:  call,
			Provider: ie.Provider,
			Message:  ie.Message,
		},
	}
	return a.recordAndSave(ctx, task.ID, state, ev)
}

// inferenceRetryBackoff is the sleep between two physical model calls after a
// retriable failure: the vendor's Retry-After when it gave one, else the base
// doubled by the call index up to a 30s ceiling.
func inferenceRetryBackoff(base, retryAfter time.Duration, call int) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	const ceiling = 30 * time.Second
	d := base
	for range call {
		if d >= ceiling/2 {
			return ceiling
		}
		d *= 2
	}
	return d
}

// publicInferenceReason is the user-facing summary for a run paused by a model
// failure a retry cannot fix. It says what a person needs to know and nothing the
// vendor wrote — the raw error lives on the inference.failed ledger entry.
func publicInferenceReason(class shadway.InferenceErrorClass) string {
	switch class {
	case shadway.InferenceBilling:
		return "The model provider needs billing attention."
	case shadway.InferenceAuth:
		return "The model provider credentials need attention."
	case shadway.InferencePermission:
		return "The model provider rejected access."
	case shadway.InferenceInvalidRequest:
		return "The planner sent a request the model rejected."
	case shadway.InferenceModelUnavailable:
		return "The selected model is unavailable."
	default:
		return "The planner is temporarily unavailable."
	}
}

// planFailed decides what a model-call error means for the run. The planner
// classified it; the loop's policy is entirely in terms of that class:
//
//   - retriable (transient, rate limited) and the in-step retries are spent:
//     the wake backs off and re-plans later, like a truncated wake — the
//     world has not changed, only the vendor's availability.
//   - anything a retry cannot fix — no credits, a revoked key, a request the
//     model rejects, a model the vendor no longer serves: the run pauses,
//     resumably, with the reason in its summary. A person has to act, and
//     "paused: billing: Insufficient credits" is the whole truth of the
//     situation; a workflow that died with a stack trace is not.
//   - anything unclassified (a cancellation, a bug in the tool source): the
//     wake fails as before — that is infrastructure, not the vendor.
func (a *Agent) planFailed(ctx dbos.Context, task Task, state *State, wake int, ie *shadway.InferenceError) (Plan, *Outcome, error) {
	// Policy only: the physical call was already recorded as an inference.failed
	// entry, which carries the vendor's own message for an operator. The run
	// pauses (resumably) with a reason a person can act on — never the vendor's
	// raw text, which must not become user-visible truth.
	out, err := a.finish(ctx, task.ID, state, StatusPaused, publicInferenceReason(ie.Class))
	if err != nil {
		return Plan{}, nil, err
	}
	return Plan{}, &out, nil
}

// planWakeFailed ends a wake that produced no usable plan: it counts the
// failure, backs off, and pauses the run only after a sustained run of them.
func (a *Agent) planWakeFailed(ctx dbos.Context, task Task, state *State, wake int, kind, note string) (Plan, *Outcome, error) {
	state.PlanFailures++
	ev := Event{
		ID:   eventOperationID(task.ID, wake, kind),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: kind, Detail: note},
		Note: note,
	}
	if err := a.recordAndSave(ctx, task.ID, state, ev); err != nil {
		return Plan{}, nil, err
	}
	if state.PlanFailures >= a.cfg.MaxPlanFailures {
		out, err := a.finish(ctx, task.ID, state, StatusPaused,
			fmt.Sprintf("planning failed on %d consecutive wakes; needs attention: %s", state.PlanFailures, note))
		if err != nil {
			return Plan{}, nil, err
		}
		return Plan{}, &out, nil
	}
	return Plan{Next: Directive{Kind: DirectiveSleep, After: planBackoff(a.cfg.PlanBackoff, state.PlanFailures)}}, nil, nil
}

// noProgress handles a wake that planned but ran no action and only continued,
// once a run of them has reached MaxNoProgressWakes. It records the break, then
// either backs off (parking as a sleep, so the next wake re-plans after a pause)
// or, once the run reaches MaxPlanFailures, pauses the mandate for attention. A
// non-nil Outcome means the run ended. The counter itself is advanced by the
// caller and persisted here.
func (a *Agent) noProgress(ctx dbos.Context, task Task, state *State, wake int) (*Outcome, error) {
	note := fmt.Sprintf("planner made no progress on %d consecutive wakes", state.NoProgressWakes)
	ev := Event{
		ID:   eventOperationID(task.ID, wake, "no_progress"),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: "no_progress", Detail: note},
		Note: note,
	}
	if err := a.recordAndSave(ctx, task.ID, state, ev); err != nil {
		return nil, err
	}
	if state.NoProgressWakes >= a.cfg.MaxPlanFailures {
		out, err := a.finish(ctx, task.ID, state, StatusPaused,
			"the planner is not making progress and needs attention")
		if err != nil {
			return nil, err
		}
		return &out, nil
	}
	// Back off: park as a sleep so the person sees "waiting" rather than a spin,
	// and the next wake re-plans after the pause.
	if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkSleep}); err != nil {
		return nil, err
	}
	if _, err := dbos.Sleep(ctx, planBackoff(a.cfg.NoProgressBackoff, state.NoProgressWakes)); err != nil {
		return nil, fmt.Errorf("agent: no-progress backoff: %w", err)
	}
	return nil, nil
}

// bindContinuations decides which open continuations a DirectiveAwait binds to.
// It refuses (ok=false) when an action this wake was blocked (nothing to wait
// for), when nothing is open, or when several are open and the model named none
// (ambiguous). Named ids must all be open. On success it returns the bound ids —
// the only continuations a later inbound event may satisfy.
func bindContinuations(state *State, named []string, blocked bool) (bound []string, ok bool) {
	if blocked {
		return nil, false
	}
	open := openContinuations(state.Continuations)
	if len(open) == 0 {
		return nil, false
	}
	if len(named) > 0 {
		// A wait may be named by its short handle ("w2", as the working set
		// shows it) or its full id; bind the full id either way.
		resolved := make([]string, 0, len(named))
		for _, id := range named {
			if n, ok := shortIndex(id, "w"); ok && n <= len(state.Continuations) {
				id = state.Continuations[n-1].ID
			}
			resolved = append(resolved, id)
		}
		named = resolved
		isOpen := make(map[string]bool, len(open))
		for _, c := range open {
			isOpen[c.ID] = true
		}
		for _, id := range named {
			if !isOpen[id] {
				return nil, false
			}
		}
		return named, true
	}
	if len(open) == 1 {
		return []string{open[0].ID}, true
	}
	return nil, false // several open, none named: ambiguous, so refuse
}

func openContinuations(cs []Continuation) []Continuation {
	var out []Continuation
	for _, c := range cs {
		if c.Status == ContinuationOpen {
			out = append(out, c)
		}
	}
	return out
}

// continuationByID returns a pointer to the continuation with the given id, or
// nil. The pointer is into state.Continuations so a caller can mutate its status.
func continuationByID(state *State, id string) *Continuation {
	for i := range state.Continuations {
		if state.Continuations[i].ID == id {
			return &state.Continuations[i]
		}
	}
	return nil
}

// isSelfEcho reports whether an inbound signal is the task's own outbound message
// coming back — its message id matches an open continuation's outbound receipt.
func isSelfEcho(state *State, sig Signal) bool {
	mid := signalMessageID(sig)
	if mid == "" {
		return false
	}
	for _, c := range state.Continuations {
		if c.OutboundMessageID != "" && c.OutboundMessageID == mid {
			return true
		}
	}
	return false
}

// satisfyBound marks the continuations the current park bound to as satisfied by
// the signal that woke the task. An operation wait is special: only a terminal
// operation wake for that exact operation satisfies it. A need or blocked wake
// still wakes the planner (the caller clears ParkedOn regardless), but leaves
// the wait open so the parent can answer the need and keep waiting. Every other
// continuation kind is satisfied by any inbound message, as before.
func satisfyBound(state *State, sig Signal) {
	if kind, _ := sig.Data["kind"].(string); kind == SignalConfigurationChanged {
		// The person changed the task's instructions. That wakes the planner to
		// read them, and answers nothing it was waiting on: a reply it awaits
		// has still not come.
		return
	}
	inboundMessageID := signalMessageID(sig)
	for _, id := range state.ParkedOn {
		c := continuationByID(state, id)
		if c == nil || c.Status != ContinuationOpen {
			continue
		}
		if c.Kind == ContinuationDecision {
			// Settled by satisfyDecisions, and only by its own answer.
			continue
		}
		if c.Kind == ContinuationOperation {
			if signalSatisfiesOperation(sig, c.OperationID) {
				c.Status = ContinuationSatisfied
				c.SatisfiedBy = c.OperationID
			}
			continue
		}
		c.Status = ContinuationSatisfied
		c.SatisfiedBy = inboundMessageID
	}
}

// configurationChanged reports whether the task's authority or the person's
// instructions changed since the wake loaded it. A plan made under the older
// one is not carried out under the newer one.
func configurationChanged(fresh, loaded Task) bool {
	return fresh.ConfigVersion != loaded.ConfigVersion || !reflect.DeepEqual(fresh.Mandate, loaded.Mandate)
}

// noteConfigurationChange points the model at instructions the person changed
// since it last planned. The instructions themselves are in the task contract;
// the notice says they are new, because a model mid-task otherwise carries on
// with the plan it already has. Prod: a person asked a running job to also
// read the comments, and it finished without them.
func noteConfigurationChange(st *State, task Task) {
	if task.ConfigVersion == 0 || st.ConfigVersion == task.ConfigVersion {
		return
	}
	if st.ConfigVersion != 0 {
		st.Progress.notice("The person changed this task's instructions while you worked; the task contract has them, newest last. Do what they now ask: add a plan step for any new work, and finish only once it is done or you have said why it can't be.")
		// The person's change is new work for the finish check to see through,
		// not more of the refusals that came before it.
		st.Progress.RejectedFinishes = 0
	}
	st.ConfigVersion = task.ConfigVersion
}

// operationWakeTerminal reports whether an operation wake kind means the
// operation reached a resting state. These four kinds are a wire contract with
// the operation runtime (shadwayd/internal/operation, WakeTerminal); the runtime
// defines the same strings and the parent reads them here. The need and blocked
// kinds are deliberately absent: they wake the planner without ending the wait.
func operationWakeTerminal(kind string) bool {
	switch kind {
	case "operation.completed", "operation.failed", "operation.canceled", "operation.indeterminate":
		return true
	default:
		return false
	}
}

// foldOperationOutcome maintains the operation-failure run. Only terminal
// operation wakes move it: completed resets, failed and indeterminate advance.
// Canceled is neutral — a stop by command says nothing about whether the next
// attempt would work — and every non-operation signal is ignored.
func foldOperationOutcome(state *State, sig Signal) {
	switch kind, _ := sig.Data["kind"].(string); kind {
	case "operation.completed":
		state.OperationFailures = 0
	case "operation.failed", "operation.indeterminate":
		if state.OperationFailures < math.MaxInt {
			state.OperationFailures++
		}
	}
}

// signalSatisfiesOperation reports whether a wake signal is a terminal wake for
// the named operation: its kind is terminal and its payload names this exact
// operation. This is what keeps a wait on one operation from being closed by
// another operation's terminal wake, or by its own progress or need wakes.
func signalSatisfiesOperation(sig Signal, operationID string) bool {
	if operationID == "" {
		return false
	}
	kind, _ := sig.Data["kind"].(string)
	if !operationWakeTerminal(kind) {
		return false
	}
	payload, ok := sig.Data["payload"].(map[string]any)
	if !ok {
		return false
	}
	got, _ := payload["operation"].(string)
	return got == operationID
}

// operationStatusTerminal reports whether an operation status means the operation
// reached a resting state. These four strings mirror the storage.Op* terminal
// statuses (shadwayd/internal/storage); the runtime writes them and the parent
// reads them off a snapshot to decide when to stop carrying an operation ref.
func operationStatusTerminal(status string) bool {
	switch status {
	case "completed", "failed", "canceled", "indeterminate":
		return true
	default:
		return false
	}
}

// loadOperationSnapshots reads one bounded snapshot of every open operation the
// task holds, in a single batched step before the prompt is compiled. The
// compiler renders these as "operations in flight". A snapshot that comes back
// terminal is rendered once this wake from the staged view, then its ref is
// dropped from State.Operations so the parent stops carrying and re-reading a
// finished operation. An id the runtime no longer knows (omitted from the batch)
// is dropped the same way: a reaped operation is gone, not still in flight. A nil
// reader (Deps.Operations unset) leaves the task inert here.
func (a *Agent) loadOperationSnapshots(ctx dbos.Context, state *State, wake int) error {
	state.OperationSnapshots = nil
	if a.deps.Operations == nil || len(state.Operations) == 0 {
		return nil
	}
	ids := make([]string, len(state.Operations))
	for i, op := range state.Operations {
		ids[i] = op.ID
	}
	snaps, err := dbos.RunAsStep(ctx, func(c context.Context) ([]OperationSnapshot, error) {
		return a.deps.Operations.Snapshots(c, ids)
	})
	if err != nil {
		return fmt.Errorf("agent: load operation snapshots: %w", err)
	}
	state.OperationSnapshots = snaps

	seen := make(map[string]bool, len(snaps))
	terminal := make(map[string]bool, len(snaps))
	for _, s := range snaps {
		seen[s.ID] = true
		if operationStatusTerminal(s.Status) {
			terminal[s.ID] = true
		}
	}
	for _, s := range snaps {
		if terminal[s.ID] {
			confirmOperationAttempt(state, s, wake)
		}
	}
	kept := state.Operations[:0]
	for _, op := range state.Operations {
		if terminal[op.ID] || !seen[op.ID] {
			continue
		}
		kept = append(kept, op)
	}
	state.Operations = kept
	return nil
}

// confirmOperationAttempt records a finished operation's result on the
// attempt that placed it, before the operation's ref is dropped: the
// operation, the wake its result arrived, and its evidence. Without it the
// result is citable only on the wake the snapshot shows it, and an action
// whose Verify steps read every write back would close its item only as
// unconfirmed. Only runtime-recorded evidence confirms; an operation that
// completed with none (an app's send tool) stays unconfirmed. One that only
// observed (a browser run that read pages) counts as the read it was.
func confirmOperationAttempt(st *State, snap OperationSnapshot, wake int) {
	for _, ref := range st.Operations {
		if ref.ID != snap.ID {
			continue
		}
		for i := range st.Attempts {
			at := &st.Attempts[i]
			if at.ExecutionEventID != ref.CausedBy {
				continue
			}
			at.OperationID, at.ResultWake = snap.ID, wake
			if snap.Status != "completed" || len(snap.EvidenceRefs) == 0 {
				continue
			}
			at.EvidenceRefs = slices.Clone(snap.EvidenceRefs[:min(len(snap.EvidenceRefs), maxAttemptEvidence)])
			if snap.Observed {
				at.Read = true
			}
			if at.Effect == "" {
				at.Effect = EffectConfirmed
			}
		}
		return
	}
}

// maxAttemptEvidence bounds the evidence refs kept on one attempt; a browser
// run's captures are capped well below it.
const maxAttemptEvidence = 100

// signalMessageID reads the inbound provider message id from an event signal's
// payload, when present.
func signalMessageID(sig Signal) string {
	payload, ok := sig.Data["payload"].(map[string]any)
	if !ok {
		return ""
	}
	id, _ := payload["message_id"].(string)
	return id
}

// recordUnmatchedEvent ledgers an inbound event the wait ignored (a self-echo),
// so the audit shows the task saw it and chose not to wake on it.
func (a *Agent) recordUnmatchedEvent(ctx dbos.Context, task Task, state *State, wake, repark int, reason string) error {
	return a.recordAndSave(ctx, task.ID, state, Event{
		ID:   eventOperationID(task.ID, wake, fmt.Sprintf("unmatched_%d", repark)),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: "unmatched_event", Detail: reason},
		Note: "ignored an inbound event: " + reason,
	})
}

// recordAwaitRefused ledgers a wait the loop would not grant, so the audit and
// the planner both see why the run continued instead of parking.
func (a *Agent) recordAwaitRefused(ctx dbos.Context, task Task, state *State, wake int, blocked bool) error {
	detail := "no open continuation to wait on"
	if blocked {
		detail = "an action this wake did not succeed, so there is nothing to wait for"
	}
	return a.recordAndSave(ctx, task.ID, state, Event{
		ID:   eventOperationID(task.ID, wake, "await_refused"),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: "await_refused", Detail: detail},
		Note: "await refused: " + detail,
	})
}

// retriableInference is the step retry predicate: only a classified,
// retriable model failure is retried in place.
func retriableInference(err error) bool {
	var ie *shadway.InferenceError
	return errors.As(err, &ie) && ie.Class.Retriable()
}

// preflight compiles every proposal in a wake's plan into an executable action,
// recording an action.rejected entry for each one the compiler refuses. It
// returns the compiled actions and whether the whole plan was accepted.
//
// The plan is all-or-nothing: any rejection refuses the entire turn (accepted =
// false, no actions returned), so a malformed turn produces zero effects and the
// loop re-plans with the rejections in the model's view. This is deliberate — a
// model's tool-call list is not a promise that its calls are independent, and
// executing the half that happened to validate can be worse than executing none.
// A compile error that is not a [*ProposalError] is infrastructure and fails the
// run.
func (a *Agent) preflight(ctx dbos.Context, task Task, state *State, proposals []shadway.ProposedAction, wake int) ([]shadway.Action, bool, error) {
	actions := make([]shadway.Action, 0, len(proposals))
	rejected := false
	for i, proposal := range proposals {
		action, err := a.compileProposal(ctx, task, state, proposal)
		if err != nil {
			var pe *ProposalError
			if !errors.As(err, &pe) {
				return nil, false, fmt.Errorf("agent: compile proposal %q (wake %d): %w", proposal.Name, wake, err)
			}
			if err := a.recordRejection(ctx, task.ID, state, wake, i, pe); err != nil {
				return nil, false, err
			}
			rejected = true
			continue
		}
		if prior, blocked := repeatBlocked(*state, action, task.Mandate.Version); blocked && a.cfg.GuardMode != GuardOff {
			detail := fmt.Sprintf("%s %s repeats %s, which already failed and cannot succeed by retrying (%s)",
				action.Name, attemptTarget(action), prior.ID, prior.Error)
			if a.cfg.GuardMode == GuardEnforce {
				state.Progress.notice("refused: %s. Try something different.", detail)
				pe := &ProposalError{Proposal: proposal, Reason: RejectRepeatBlocked}
				if err := a.recordRejection(ctx, task.ID, state, wake, i, pe); err != nil {
					return nil, false, err
				}
				rejected = true
				continue
			}
			state.Progress.notice("warning: %s", detail)
			if err := a.recordGuardNote(ctx, task.ID, state, wake, fmt.Sprintf("repeat_would_block:%d", i), detail); err != nil {
				return nil, false, err
			}
		}
		if prior, dup := duplicateWrite(*state, action); dup && a.cfg.GuardMode != GuardOff {
			detail := fmt.Sprintf("%s %s is identical to %s, which already went through", action.Name, attemptTarget(action), prior.ID)
			if a.cfg.GuardMode == GuardEnforce {
				state.Progress.notice("refused: %s. Doing it twice would repeat the effect. If a second one is really needed, say what is different, or ask the person.", detail)
				pe := &ProposalError{Proposal: proposal, Reason: RejectDuplicateWrite}
				if err := a.recordRejection(ctx, task.ID, state, wake, i, pe); err != nil {
					return nil, false, err
				}
				rejected = true
				continue
			}
			state.Progress.notice("warning: %s", detail)
			if err := a.recordGuardNote(ctx, task.ID, state, wake, fmt.Sprintf("duplicate_would_block:%d", i), detail); err != nil {
				return nil, false, err
			}
		}
		actions = append(actions, action)
	}
	if rejected {
		note := Event{
			ID:   eventOperationID(task.ID, wake, "plan_rejected"),
			Kind: EventLoopNote,
			Wake: wake,
			Loop: &ledger.LoopEvent{Code: "plan_rejected", Detail: "one or more proposals were invalid"},
			Note: "plan rejected: one or more proposals were invalid; nothing was executed",
		}
		if err := a.recordAndSave(ctx, task.ID, state, note); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	return actions, true, nil
}

// compileProposal turns one proposal into an executable action, or a
// [*ProposalError]. A proposal the model failed to encode (unparseable
// arguments) or failed to name is refused with no schema needed; a named
// proposal is handed to the [ProposalCompiler], which resolves and validates it.
// With no compiler wired — the legacy literal path — a named proposal passes
// through carrying only what the model supplied.
func (a *Agent) compileProposal(ctx dbos.Context, task Task, state *State, p shadway.ProposedAction) (shadway.Action, error) {
	if p.ParseError != "" {
		return shadway.Action{}, &ProposalError{Proposal: p, Reason: RejectUnparseable}
	}
	if p.Name == "" {
		return shadway.Action{}, &ProposalError{Proposal: p, Reason: RejectUnknownTool}
	}
	if a.deps.ActionCompiler == nil {
		return shadway.Action{
			Name: p.Name, Params: p.Params, Basis: p.Basis, IssueID: p.IssueID, Cites: p.Cites,
		}, nil
	}
	return dbos.RunAsStep(ctx, func(c context.Context) (shadway.Action, error) {
		return a.deps.ActionCompiler.Compile(c, task, *state, p)
	})
}

// recordRejection ledgers one refused proposal as an action.rejected entry. The
// gateway never saw it; this is the audit that the model asked for something it
// could not have, and the note the planner reads next turn.
func (a *Agent) recordRejection(ctx dbos.Context, taskID string, state *State, wake, idx int, pe *ProposalError) error {
	ev := Event{
		ID:   actionEventID(taskID, wake, idx, "rejected"),
		Kind: EventActionRejected,
		Wake: wake,
		Rejection: &ledger.Rejection{
			Proposal: pe.Proposal,
			Reason:   string(pe.Reason),
			Fields:   pe.Fields,
		},
		Note: pe.Error(),
	}
	return a.recordAndSave(ctx, taskID, state, ev)
}

// recordGuardNote records a working-set guard's decision (or, in warn mode, the
// decision it would have made) as a loop note, so the audit shows what each
// guard did to a run and warn mode can be judged from real traffic before it
// enforces. key must be unique within the wake.
func (a *Agent) recordGuardNote(ctx dbos.Context, taskID string, state *State, wake int, key, detail string) error {
	code, _, _ := strings.Cut(key, ":")
	return a.recordAndSave(ctx, taskID, state, Event{
		ID:   eventOperationID(taskID, wake, "guard:"+key),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: code, Detail: clipString(detail, 1000)},
		Note: code + ": " + clipString(detail, 1000),
	})
}

// planBackoff doubles the base per consecutive failed wake, capped at an hour:
// long enough that a transient model problem clears, short enough that a
// mandate with a deadline is not silently lost to it.
func planBackoff(base time.Duration, failures int) time.Duration {
	const ceiling = time.Hour
	d := base
	for i := 1; i < failures; i++ {
		if d >= ceiling/2 {
			return ceiling
		}
		d *= 2
	}
	return min(d, ceiling)
}

// act evaluates one proposed action and carries out the gateway's verdict.
// It returns a non-nil [Outcome] only when the action forces the whole run to
// terminate (a pause that timed out); otherwise it records the event and returns
// nil to continue.
func (a *Agent) act(ctx dbos.Context, task Task, state *State, action shadway.Action, now time.Time, wake, idx int, inputRef string, blocked, executed *bool) (*Outcome, error) {
	decision := gateway.Evaluate(task.Mandate, action, state.GatewayState(), now)

	// Platform admission: a structural denial that clears with time (a capability
	// rate limit or a quiet-hours gate, both stamped with a future RetryAt) is
	// waited out durably here and the SAME action re-admitted, rather than surfaced
	// as a denial the planner must re-propose. The wait lives inside this action, so
	// it charges no planner inference, no recovery budget, and no wake: a task
	// deferred a hundred times over weeks never nears the wake limit. admit runs
	// before the requirements layer so the adversarial verifier is not spent on an
	// action that is only going to wait. See admit.
	admitted, admittedAt, err := a.admit(ctx, task, state, action, decision, now, wake, idx)
	if err != nil {
		return nil, err
	}
	decision, now = admitted, admittedAt

	// The requirements layer narrows the gateway's verdict by the action's
	// consequence: it enforces basis sufficiency and numeric grounding, runs the
	// adversarial verifier when one is required, and upgrades an allowed action to
	// a human-approval pause when consequence demands it. It only ever tightens.
	decision, verification, err := a.applyRequirements(ctx, task, state, action, decision, wake, idx)
	if err != nil {
		return nil, err
	}
	// A placement-mode action opens a durable operation the runtime then drives
	// for minutes or days. Cap how many a task may have open at once so a planner
	// cannot fan out unboundedly — each open operation is real concurrent work and
	// live authority to refresh. The cap is runtime-owned; the model cannot widen
	// it, and hitting it is a denial the planner reads and can wait out, not an
	// error. Only override an otherwise-permitted action; a decision already
	// denied for another reason keeps its own reason.
	if action.Execution == shadway.ExecutionOperation &&
		decision.Verdict != shadway.Deny &&
		len(state.Operations) >= a.cfg.MaxOpenOperationsPerTask {
		decision = shadway.Decision{
			Verdict:        shadway.Deny,
			Reason:         "operations:limit",
			Rule:           decision.Rule,
			MandateVersion: decision.MandateVersion,
		}
	}
	ev := Event{
		ID: actionEventID(task.ID, wake, idx, "execution"), Kind: EventActionExecuted, Wake: wake,
		Action: action, Decision: decision, Consequence: action.Consequence, Verification: verification,
	}

	// One deterministic idempotency key per action attempt, derived from the task's
	// own coordinates so a crash-recovery replay recomputes the identical key and
	// the channel dedupes rather than double-executes. The approved-after-pause path
	// reuses the same key: it is the same logical effect, merely authorized by a
	// human instead of a rule.
	key := executionKey(task.ID, wake, idx)

	// obs, when set by an executing branch below, is the reconciler's judgment
	// of the action's real effect; it is applied and recorded AFTER the
	// execution event, as its own entry.
	var obs *shadway.Observation

	switch decision.Verdict {
	case shadway.Allow:
		outcome, executedAt, err := a.executeAdmitted(ctx, task, action, decision, key, inputRef, now, wake, idx)
		if err != nil {
			return nil, err
		}
		// The clock advanced across any platform-admission waits, so authority is
		// charged at the time the effect actually ran, not the time it was proposed.
		now = executedAt
		ev.Result = &outcome.Result
		obs = outcome.Observation
		a.chargeAuthorized(task.Mandate, state, action, now)

	case shadway.Pause:
		topic := signalTopic(task.ID, wake, idx)
		route, routed := task.Mandate.Approvals.RouteFor(consequenceLevel(action))
		timeout := a.cfg.ApprovalTimeout
		if routed {
			timeout = route.TimeoutOr(a.cfg.ApprovalTimeout)
		}
		if err := a.notifyApproval(ctx, task, action, decision, topic, now, timeout, route, routed); err != nil {
			return nil, err
		}
		wait, err := a.awaitApproval(ctx, task, topic, now, timeout, route, routed)
		if err != nil {
			return nil, err
		}
		sig := wait.sig
		switch {
		case wait.skipped:
			// Nobody answered and the route says to go on without this action.
			// Silence is never consent: the action does not run, and the planner
			// reads why (and, for a fallback, the safe alternative) from the note.
			ev.Note = "skipped: no answer within " + wait.waited.String()
			if route.OnTimeout == shadway.OnTimeoutFallback {
				ev.Note = "skipped, use the fallback instead: " + route.Fallback
			}

		case !wait.received:
			// No human answered in time. Record the abandoned pause and end the run
			// as resumable — a later signal can start a fresh run to continue.
			if a.deps.ApprovalObserver != nil {
				key := notificationOperationID(task.ID, topic)
				expiresAt := now.Add(wait.waited)
				if err := voidStep(ctx, func(c context.Context) error {
					return a.deps.ApprovalObserver.ExpireApproval(c, key, expiresAt)
				}); err != nil {
					return nil, fmt.Errorf("agent: expire approval: %w", err)
				}
			}
			ev.Note = "no approval within " + wait.waited.String()
			if err := a.recordAndSave(ctx, task.ID, state, ev); err != nil {
				return nil, err
			}
			out, err := a.finish(ctx, task.ID, state, StatusPaused, "awaiting human approval; timed out")
			if err != nil {
				return nil, err
			}
			return &out, nil

		case sig.Approved:
			if sig.ActionDigest != "" && sig.ActionDigest != ActionDigest(action) {
				ev.Decision = shadway.Decision{
					Verdict:        shadway.Deny,
					Reason:         "approval_binding_mismatch",
					Rule:           decision.Rule,
					MandateVersion: decision.MandateVersion,
				}
				ev.Note = "approval did not match the captured action"
				break
			}
			if err := applyProtectedApproval(&action, sig.ProtectedDisclosures); err != nil {
				ev.Decision = shadway.Decision{
					Verdict: shadway.Deny, Reason: "protected_approval_binding_mismatch",
					Rule: decision.Rule, MandateVersion: decision.MandateVersion,
				}
				ev.Note = err.Error()
				break
			}
			// Approval does not freeze structural authority. Re-check with a fresh
			// clock after the wait so expiry, quiet hours, and rate limits cannot be
			// crossed while a notification sits unanswered.
			executionAt, err := a.clockNow(ctx)
			if err != nil {
				return nil, err
			}
			fresh := gateway.Evaluate(task.Mandate, action, state.GatewayState(), executionAt)
			if fresh.Verdict == shadway.Deny {
				ev.Decision = fresh
				ev.Note = "human approval arrived after authority changed: " + fresh.Reason
				break
			}
			now = executionAt
			// A human authorized this specific action. Upgrade the verdict to a
			// human-approved Allow — which satisfies the proxy's interlock — and
			// execute it. Approving THIS action (rather than merely unblocking the
			// loop) is what makes approval meaningful and avoids re-pausing the same
			// boundary on the next wake.
			approved := shadway.Decision{
				Verdict:        shadway.Allow,
				Reason:         "human_approved",
				Rule:           decision.Rule,
				MandateVersion: decision.MandateVersion,
			}
			outcome, err := a.executeAction(ctx, task, action, approved, key, sig.InputRef)
			if err != nil {
				return nil, err
			}
			ev.Result = &outcome.Result
			obs = outcome.Observation
			ev.Note = "human approved: " + sig.Note
			a.chargeAuthorized(task.Mandate, state, action, executionAt)

		default:
			// The human explicitly declined; the action does not execute.
			ev.Note = "human declined: " + sig.Note
		}

	case shadway.Deny:
		ev.Note = "denied: " + decision.Reason
	}

	// Maintain the consecutive-failure run the escalation reads. Only an EXECUTED
	// action (Result set) moves it — a denial or a declined pause is not a failure
	// of execution — and any success resets it. The signal is the transport result;
	// reconciliation is authoritative when present: confirmed resets the run;
	// refuted or unknown advances it even if the transport returned OK.
	if ev.Result != nil {
		effectiveSuccess := ev.Result.OK
		if obs != nil {
			effectiveSuccess = obs.Status == shadway.ObservationConfirmed
		}
		if effectiveSuccess {
			state.ConsecutiveFailures = 0
		} else if state.ConsecutiveFailures < math.MaxInt {
			state.ConsecutiveFailures++
		}
	}
	if condition, ok := recoveryCondition(ev.Decision, ev.Result, obs); ok {
		// RecoveryAttempts persists through the state store, and Postgres jsonb
		// rejects U+0000 inside strings, so unlike the transient composite keys
		// elsewhere this one must not use NUL as its separator.
		key := action.Name + "\x1f" + string(condition)
		if state.RecoveryAttempts == nil {
			state.RecoveryAttempts = make(map[string]int)
		}
		state.RecoveryAttempts[key]++
		decision := shadway.DecideRecovery(task.Mandate.Recovery, action, condition, state.RecoveryAttempts[key])
		ev.Recovery = &decision
	}

	// An action that did not succeed is blocked: denied or declined (no result),
	// or run and failed (a bad transport result, or reconciliation that refuted
	// it). The caller uses this to refuse a wait — a reply cannot be awaited from
	// an action that never sent anything.
	succeeded := ev.Result != nil && ev.Result.OK && (obs == nil || obs.Status == shadway.ObservationConfirmed)
	if blocked != nil && !succeeded {
		*blocked = true
	}
	// An action that produced a result ran — the wake did something in the world,
	// which the no-progress breaker reads to tell a working wake from a spinning
	// one (a wake whose only actions were denied, or that ran none at all).
	if executed != nil && ev.Result != nil {
		*executed = true
	}

	// Book the entry honestly: an action that produced no result did not execute,
	// so it is a denial, never an execution. This is the load-bearing half of the
	// audit fix — a denied send must never appear in the chain as action.executed.
	if ev.Result == nil {
		ev.Kind = EventActionDenied
	}

	// A placement-mode action did not finish an effect; it opened a durable
	// operation the runtime now drives. Book it as operation.opened, never
	// action.executed, so the chain never reads a 45-minute call as a done deal.
	// Hang an OperationRef the parent carries across sleeps, so a resumed wake
	// knows what it is still waiting on without replaying the operation's history.
	if succeeded && ev.Result.Operation != nil {
		ev.Kind = EventOperationOpened
		state.Operations = append(state.Operations, OperationRef{
			ID:       ev.Result.Operation.ID,
			Kind:     ev.Result.Operation.Kind,
			CausedBy: ev.ID,
			OpenedAt: now,
		})
	}

	if err := a.recordAndSave(ctx, task.ID, state, ev); err != nil {
		return nil, err
	}

	// Reconciliation follows execution as its own recorded event: the transport
	// result and the judgment of the world stay separate entries, and the
	// judgment's verified knowledge lands in the task's world state before the
	// state save that rides recordAndSave.
	if obs != nil {
		obsID := actionEventID(task.ID, wake, idx, "reconciliation")
		if err := applyObservation(state, action, *obs, now, obsID); err != nil {
			return nil, fmt.Errorf("agent: apply reconciliation knowledge: %w", err)
		}
		obsEv := Event{
			ID:          obsID,
			Kind:        EventActionReconciled,
			Wake:        wake,
			Action:      action,
			Observation: obs,
			Note:        "reconciled: " + string(obs.Status),
		}
		if err := a.recordAndSave(ctx, task.ID, state, obsEv); err != nil {
			return nil, err
		}
	}

	// Report progress to the person from what actually happened, not what the model
	// said. Only a successful, confirmed action counts: a denial, a decline, or a
	// transport/reconciliation failure did not change the world and must not read
	// as if it did. The observer turns this receipt into "Sent an email to X".
	if succeeded {
		reported := action
		result := *ev.Result
		if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeProgress, Action: &reported, Result: &result}); err != nil {
			return nil, err
		}
		// Open any causal wait this action created (a sent email's reply). Only a
		// real, successful action can open one — that is what makes "waiting for a
		// reply" unreachable without a message actually sent.
		if a.deps.ContinuationDeriver != nil {
			for n, c := range a.deps.ContinuationDeriver.Derive(action, *ev.Result) {
				c.ID = continuationID(task.ID, wake, idx, n)
				c.CausedBy = ev.ID
				c.OpenedAt = now
				c.Status = ContinuationOpen
				state.Continuations = append(state.Continuations, c)
			}
		}
	}
	return nil, nil
}

// admit durably waits out a structural temporal denial and re-admits the same
// action, so the loop retries the pending action after its window reopens instead
// of surfacing a denial the planner must re-propose. It returns the resolved
// decision and the clock reading it was made at.
//
// It parks only on a temporal denial: a capability rate limit or a quiet-hours
// gate, which the gateway stamps with a future RetryAt. Every other verdict
// (Allow, Pause, or a lifetime/authority Deny with no RetryAt) returns unchanged.
// Each park is one dbos.Recv on the action's admit topic: the timer is the durable
// wake, and an early admission-change signal (Phase 7) resumes sooner; either way
// the loop re-reads the clock and re-admits atomically, since the window may have
// moved and no allowance is held while waiting.
//
// A denial whose window would still be shut past the mandate's expiry is not
// waited on: no wait can authorize it. It is rewritten to a plain authority denial
// (RetryAt cleared) so the caller records it as a spent-authority denial the
// planner sees, exactly as a lifetime cap is surfaced today, rather than parking a
// run until it expires.
func (a *Agent) admit(ctx dbos.Context, task Task, state *State, action shadway.Action, decision shadway.Decision, now time.Time, wake, idx int) (shadway.Decision, time.Time, error) {
	if !isTemporalDenial(decision) {
		return decision, now, nil
	}
	// The durable wait inserts steps into the loop, so it is guarded by a named
	// patch: a workflow that started before this code shipped and is mid-way through
	// the old handling of a temporal denial (a recovery re-plan recorded in its
	// history) replays that old shape instead of a wait it never took. A run that
	// reaches a denial after the deploy takes the wait. See docs/ADMISSION-DEPLOY.md.
	patched, err := dbos.Patch(ctx, patchAdmissionGateWait)
	if err != nil {
		return decision, now, err
	}
	if !patched {
		// Pre-admission behavior: the temporal denial is not waited out here; it flows
		// to the planner's recovery path as it did before durable waits existed.
		return decision, now, nil
	}
	for park := 0; isTemporalDenial(decision); park++ {
		if task.Mandate.Expired(decision.RetryAt) {
			decision.Reason = "authority_limit_exceeded"
			decision.RetryAt = time.Time{}
			return decision, now, nil
		}
		if err := a.recordDeferral(ctx, "gate", task.ID, wake, idx, park, decision.Reason, decision.RetryAt); err != nil {
			return decision, now, err
		}
		if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkAdmission}); err != nil {
			return decision, now, err
		}
		wait := admissionWait(decision.RetryAt, now, a.cfg.AdmissionWaitFloor, "gate", task.ID, wake, idx, park)
		if _, _, err := a.awaitSignal(ctx, admitTopic("gate", task.ID, wake, idx), wait); err != nil {
			return decision, now, err
		}
		fresh, err := a.clockNow(ctx)
		if err != nil {
			return decision, now, err
		}
		now = fresh
		decision = gateway.Evaluate(task.Mandate, action, state.GatewayState(), now)
	}
	return decision, now, nil
}

// isTemporalDenial reports whether a decision is a structural denial that clears
// with time. The gateway stamps exactly those (a capability rate limit, a
// quiet-hours gate) with a future RetryAt. A lifetime or authority cap carries a
// zero RetryAt because no wait reopens it.
func isTemporalDenial(d shadway.Decision) bool {
	return d.Verdict == shadway.Deny && !d.RetryAt.IsZero()
}

// recordDeferral ledgers one admission park for audit and the live status stream.
// It is deliberately NOT remembered into History: a platform deferral is a runtime
// control event, not something that happened in the world, and the planner must
// never see it, since surfacing it is exactly what waiting the window out avoids.
// The dbos.Recv park is the durable replay anchor, so this note carries no replay
// weight of its own.
func (a *Agent) recordDeferral(ctx dbos.Context, kind, taskID string, wake, idx, park int, reason string, retryAt time.Time) error {
	detail := fmt.Sprintf("%s; retry_at=%s", reason, retryAt.UTC().Format(time.RFC3339))
	ev := Event{
		ID:   admissionDeferEventID(kind, taskID, wake, idx, park),
		Kind: EventLoopNote,
		Wake: wake,
		Loop: &ledger.LoopEvent{Code: "loop.deferred", Detail: detail},
	}
	return voidStep(ctx, func(c context.Context) error {
		return a.deps.Recorder.Record(c, taskID, ev)
	})
}

// applyProtectedApproval replaces every pending protected disclosure with the
// authorization reference issued for it by the approval service. Matching is by
// param and alias and is exact: missing, duplicate, or unexpected references fail
// closed before the executor can materialize anything.
func applyProtectedApproval(action *shadway.Action, authorized []shadway.ProtectedDisclosure) error {
	if len(action.PendingProtectedDisclosures) == 0 {
		if len(authorized) != 0 {
			return errors.New("agent: approval supplied unexpected protected authorizations")
		}
		return nil
	}
	if len(authorized) != len(action.PendingProtectedDisclosures) {
		return errors.New("agent: approval did not authorize every protected disclosure")
	}
	byKey := make(map[string]shadway.ProtectedDisclosure, len(authorized))
	for _, disclosure := range authorized {
		if disclosure.ParamKey == "" || disclosure.Alias == "" || disclosure.AuthorizationID == "" {
			return errors.New("agent: approval supplied an incomplete protected authorization")
		}
		key := disclosure.ParamKey + "\x00" + disclosure.Alias
		if _, exists := byKey[key]; exists {
			return errors.New("agent: approval supplied a duplicate protected authorization")
		}
		byKey[key] = disclosure
	}
	for _, pending := range action.PendingProtectedDisclosures {
		key := pending.ParamKey + "\x00" + pending.Alias
		disclosure, ok := byKey[key]
		if !ok {
			return errors.New("agent: protected authorization does not match the paused action")
		}
		action.ProtectedDisclosures = append(action.ProtectedDisclosures, disclosure)
	}
	action.PendingProtectedDisclosures = nil
	return nil
}

func recoveryCondition(decision shadway.Decision, result *shadway.Result, obs *shadway.Observation) (shadway.RecoveryCondition, bool) {
	if decision.Verdict == shadway.Deny && !decision.RetryAt.IsZero() {
		return shadway.RecoveryTemporaryDenial, true
	}
	if strings.HasPrefix(decision.Reason, "security:") && result == nil {
		return shadway.RecoverySecurityViolation, true
	}
	if obs != nil {
		switch obs.Status {
		case shadway.ObservationRefuted:
			return shadway.RecoveryVerificationRefute, true
		case shadway.ObservationUnknown:
			return shadway.RecoveryVerificationUnknown, true
		}
	}
	if result != nil && !result.OK {
		if result.Indeterminate {
			return shadway.RecoveryIndeterminate, true
		}
		return shadway.RecoveryDefinitiveFailure, true
	}
	return "", false
}

// ErrCodeNoGrant is the stable [shadway.Result].Err code recorded when an
// authorized action's capability has no grant on the task — see executeAction.
const ErrCodeNoGrant = "no_grant"

var errConfigurationChanged = errors.New("agent: mandate configuration changed before execution")

type executionAttempt struct {
	Outcome              channel.ExecuteOutcome `json:"outcome"`
	ConfigurationChanged bool                   `json:"configuration_changed"`
}

// executeAdmitted runs an allowed action, waiting out any platform-admission
// deferral the effect layer returns and re-attempting the SAME action, exactly as
// the pre-execution admit does for a gateway temporal denial. The effect layer
// defers by returning a DeferUntil rather than an error, so nothing ran and nothing
// was charged: the loop parks durably until the window clears (or an early wake
// signal arrives on the admit topic) and tries again. The wait lives inside this
// action, so a deferred effect charges no planner inference, no recovery budget,
// and no wake, and never re-plans; the deterministic idempotency key is unchanged
// across attempts, so a retry re-admits the same logical effect.
//
// It returns the executed outcome and the clock reading it ran at, which the caller
// charges authority against. A deferral whose window falls past the mandate's
// expiry is not parked: the mandate would die first, so the action resolves as a
// terminal authority_limit_exceeded failure the planner reads, never a run stuck
// waiting on a window it can never reach.
func (a *Agent) executeAdmitted(ctx dbos.Context, task Task, action shadway.Action, decision shadway.Decision, key, inputRef string, now time.Time, wake, idx int) (channel.ExecuteOutcome, time.Time, error) {
	for park := 0; ; park++ {
		outcome, err := a.executeAction(ctx, task, action, decision, key, inputRef)
		if err != nil {
			return channel.ExecuteOutcome{}, now, err
		}
		if outcome.DeferUntil.IsZero() {
			return outcome, now, nil
		}
		if task.Mandate.Expired(outcome.DeferUntil) {
			return channel.ExecuteOutcome{Result: shadway.Result{OK: false, Err: "authority_limit_exceeded"}}, now, nil
		}
		if err := a.recordDeferral(ctx, "effect", task.ID, wake, idx, park, "effect_admission", outcome.DeferUntil); err != nil {
			return channel.ExecuteOutcome{}, now, err
		}
		if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkAdmission}); err != nil {
			return channel.ExecuteOutcome{}, now, err
		}
		wait := admissionWait(outcome.DeferUntil, now, a.cfg.AdmissionWaitFloor, "effect", task.ID, wake, idx, park)
		// The park waits on a topic derived from this effect's operation id (the
		// idempotency key), so the early-wake service, which reads only that id from
		// the wait registry, can signal this exact run when its capacity pool frees.
		if _, _, err := a.awaitSignal(ctx, EffectAdmitTopic(key), wait); err != nil {
			return channel.ExecuteOutcome{}, now, err
		}
		fresh, err := a.clockNow(ctx)
		if err != nil {
			return channel.ExecuteOutcome{}, now, err
		}
		now = fresh
	}
}

// executeAction routes one action to its capability's grant and runs it through
// the executor inside a step. The decision it carries MUST be an Allow (the
// proxy enforces this); callers pass either the gateway's Allow or a
// human-approved Allow.
//
// An allowed action whose capability the task holds no grant for is an issuance
// bug — the mandate's Capabilities and the task's Grants drifted — not a model
// or infrastructure failure. It is surfaced as a failed [shadway.Result] with
// the stable code [ErrCodeNoGrant]: recorded in the ledger, visible to the
// planner on the next wake, and fatal to nothing, so one mis-issued namespace
// cannot kill an otherwise-healthy run.
func (a *Agent) executeAction(
	ctx dbos.Context,
	task Task,
	action shadway.Action,
	decision shadway.Decision,
	idempotencyKey string,
	ephemeralInputRef string,
) (channel.ExecuteOutcome, error) {
	grant, ok := task.Grant(action.Capability())
	if !ok {
		return channel.ExecuteOutcome{Result: shadway.Result{OK: false, Err: ErrCodeNoGrant}}, nil
	}
	if ephemeralInputRef != "" && a.deps.EphemeralInputCleaner == nil {
		return channel.ExecuteOutcome{}, errors.New("agent: ephemeral input cleaner is not configured")
	}
	authority := shadway.Authority{Prohibitions: task.Mandate.Prohibitions, MaxSpendMinor: task.Mandate.Limits.MaxSpendMinor}
	if a.deps.AuthorityIssuer != nil {
		issued, err := dbos.RunAsStep(ctx, func(c context.Context) (shadway.Authority, error) {
			return a.deps.AuthorityIssuer.Issue(c, task, action)
		})
		if err != nil {
			return channel.ExecuteOutcome{}, fmt.Errorf("agent: issue delegated authority: %w", err)
		}
		authority = issued
	}
	attempt, err := dbos.RunAsStep(ctx, func(c context.Context) (executionAttempt, error) {
		// Recheck inside the execution step too: approval and admission waits
		// may have outlived the configuration used to authorize this action.
		fresh, err := a.deps.Store.LoadTask(c, task.ID)
		if err != nil {
			return executionAttempt{}, err
		}
		if !reflect.DeepEqual(fresh.Mandate, task.Mandate) {
			return executionAttempt{ConfigurationChanged: true}, nil
		}
		outcome, err := a.deps.Executor.Execute(c, channel.ExecuteRequest{
			Capability:        grant.Capability,
			Action:            action,
			Decision:          decision,
			CredentialRef:     grant.CredentialRef,
			IdempotencyKey:    idempotencyKey,
			EphemeralInputRef: ephemeralInputRef,
			// Forward the mandate's constraints so a channel driving an autonomous
			// sub-agent binds it to the same limits the gateway enforces here.
			Authority: authority,
		})
		return executionAttempt{Outcome: outcome}, err
	})
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("agent: execute %q: %w", action.Name, err)
	}
	if attempt.ConfigurationChanged {
		return channel.ExecuteOutcome{}, errConfigurationChanged
	}
	outcome := attempt.Outcome
	// Bytes never enter State or the ledger. The executor is responsible for
	// storing every fetched object and replacing it with a handle inside its
	// own step; an artifact that survives to here is a wiring bug, and the loop
	// refuses it rather than serialize a body it cannot hold.
	if len(outcome.Result.Artifacts) != 0 {
		return channel.ExecuteOutcome{}, fmt.Errorf("agent: execute %q: executor returned %d unstored artifacts", action.Name, len(outcome.Result.Artifacts))
	}
	if ephemeralInputRef != "" {
		if err := voidStep(ctx, func(c context.Context) error {
			return a.deps.EphemeralInputCleaner.DeleteEphemeral(c, ephemeralInputRef)
		}); err != nil {
			return channel.ExecuteOutcome{}, fmt.Errorf("agent: delete ephemeral input: %w", err)
		}
	}
	return outcome, nil
}

// chargeAuthorized advances the running counters the gateway's limits read:
// spend, the mandate-wide action count, and — per capability — the time of this
// action, for temporal and rate limits. All are counted at authorization (not on
// execution success), so the same interpretation the gateway uses governs both
// the check and the tally, and a failing-and-retrying action cannot slip a cap by
// never "succeeding". now is captured immediately before this action's policy
// evaluation rather than shared across a potentially slow, multi-action wake.
func (a *Agent) chargeAuthorized(m shadway.Mandate, state *State, action shadway.Action, now time.Time) {
	amount := gateway.ActionAmountMinor(action)
	if amount > math.MaxInt64-state.Spent {
		state.Spent = math.MaxInt64
	} else {
		state.Spent += amount
	}
	// Advance the count budget the gateway charged this action against: a read
	// action against ReadActionCount, every other effect against the mandate-wide
	// ActionCount. This split MUST mirror the gateway's own classification in
	// gateway.Evaluate — the tally and the check share one definition of "which
	// budget" so a read can never be charged to the consequential cap or vice
	// versa.
	if action.Effect == shadway.EffectRead {
		if state.ReadActionCount < math.MaxInt {
			state.ReadActionCount++
		}
	} else if state.ActionCount < math.MaxInt {
		state.ActionCount++
	}
	if capability := action.Capability(); capability != "" {
		cl, limited := m.Limits.ForCapability(capability)
		if !limited {
			return
		}
		if cl.MaxActions > 0 {
			if state.CapabilityActionCounts == nil {
				state.CapabilityActionCounts = make(map[string]int)
			}
			if _, exists := state.CapabilityActionCounts[capability]; !exists {
				// Upgrade state written before lifetime counts were split from
				// rolling timestamps.
				state.CapabilityActionCounts[capability] = len(state.CapabilityActions[capability])
			}
			if state.CapabilityActionCounts[capability] < math.MaxInt {
				state.CapabilityActionCounts[capability]++
			}
		}
		if cl.MaxPerWindow > 0 && cl.Window > 0 {
			if state.CapabilityActions == nil {
				state.CapabilityActions = make(map[string][]time.Time)
			}
			cutoff := now.Add(-cl.Window)
			prior := state.CapabilityActions[capability]
			kept := prior[:0]
			for _, t := range prior {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			state.CapabilityActions[capability] = append(kept, now)
		}
	}
}

func (a *Agent) clockNow(ctx dbos.Context) (time.Time, error) {
	return dbos.RunAsStep(ctx, func(context.Context) (time.Time, error) {
		return a.deps.Clock.Now(), nil
	})
}

// applyDirective carries out the plan's next-wake directive. It returns a
// non-nil [Outcome] when the directive ends the run; otherwise the [Trigger]
// that explains the NEXT wake — how the model's context begins each turn is
// downstream of what ended the last one, so this function is the single place
// that mapping lives. (Trigger.Wake is stamped by the loop.)
func (a *Agent) applyDirective(ctx dbos.Context, task Task, state *State, d Directive, wake int) (stop *Outcome, next Trigger, err error) {
	if d.Kind == DirectiveDone || d.Kind == DirectiveFail {
		// A finish closes the plan through the same validation update_plan
		// uses: each result is checked against the evidence it cites.
		for _, c := range d.Steps {
			closeItem(state, c, wake)
		}
	}
	switch d.Kind {
	case DirectiveDone:
		// A success leaves no step open. A step the finish left out, or whose
		// evidence didn't hold, goes back to the model with the reason (the
		// closure's own notice) and the run plans again at once. This holds in
		// every guard mode: steps are the person's view of the job, and "Done"
		// beside "Not started" tells them something false. The budget keeps a
		// model that can't close a step from looping; past it, the checks
		// below decide as they always have.
		if open := openItemIDs(state.Plan); len(open) > 0 && a.cfg.GuardMode != GuardOff && state.Progress.RejectedFinishes < a.cfg.MaxRejectedFinishes {
			state.Progress.RejectedFinishes++
			detail := strings.Join(open, ", ") + " still open"
			if err := a.recordGuardNote(ctx, task.ID, state, wake, "finish_steps_open", detail); err != nil {
				return nil, Trigger{}, err
			}
			// Say which case it is. A step the finish gave a result whose
			// evidence did not hold already has its own "close ... refused"
			// notice; telling the model to give it a result it just gave sends
			// it re-checking an answer it already has.
			var missing, refused []string
			for _, id := range open {
				if slices.ContainsFunc(d.Steps, func(c PlanClose) bool { return c.ID == id }) {
					refused = append(refused, id)
				} else {
					missing = append(missing, id)
				}
			}
			if len(missing) > 0 {
				state.Progress.notice("finish refused: give every open step a result in finish's steps (%s has none)", strings.Join(missing, ", "))
			}
			if len(refused) > 0 {
				state.Progress.notice("finish refused: the evidence cited for %s did not hold (see its close notice). Cite the attempt (aN) or the step (eN) that shows the result, or drop the step with the reason", strings.Join(refused, ", "))
			}
			return nil, Trigger{Kind: TriggerContinue}, nil
		}
		// Finish is a check the runtime evaluates, not a claim it accepts: every
		// item needs a runtime-valid closure, every commitment must be settled,
		// nothing may still be running. Enforced, a refusal goes back to the model
		// as a notice and the run continues; past the rejection budget, or when
		// only the person can confirm what happened, the run asks them. In warn
		// mode the check only records what it would have refused.
		if unmet := checkFinish(task, *state); len(unmet) > 0 && a.cfg.GuardMode != GuardOff {
			detail := strings.Join(unmet, "; ")
			if a.cfg.GuardMode == GuardEnforce {
				state.Progress.RejectedFinishes++
				if err := a.recordGuardNote(ctx, task.ID, state, wake, "finish_rejected", detail); err != nil {
					return nil, Trigger{}, err
				}
				switch {
				case onlyUnconfirmed(*state, unmet):
					return a.requestInput(ctx, task, state, Directive{Kind: DirectiveRequestInput, Input: &InputRequest{
						Prompt: "Before I close this out, please confirm: " + detail,
					}}, wake)
				case state.Progress.RejectedFinishes > a.cfg.MaxRejectedFinishes:
					// The person is asked once per budget, not on every later
					// refusal: their answer earns the run a fresh budget.
					state.Progress.RejectedFinishes = 0
					return a.requestInput(ctx, task, state, Directive{Kind: DirectiveRequestInput, Input: &InputRequest{
						Prompt: "I believe the task is finished, but the runtime can't confirm it: " + detail + ". Is it done, or what's left?",
					}}, wake)
				}
				state.Progress.notice("finish refused: %s", detail)
				return nil, Trigger{Kind: TriggerContinue}, nil
			}
			if err := a.recordGuardNote(ctx, task.ID, state, wake, "finish_would_reject", detail); err != nil {
				return nil, Trigger{}, err
			}
		}
		// A planner's claim of success is not taken on faith. When the mandate
		// carries machine-checkable success criteria, cross-check them against
		// verified world state: a "done" whose criteria are unmet is a discrepancy —
		// recorded and refused (StatusFailed), never silently booked as a win. This
		// upholds the StatusDone contract (a non-success must never read as success)
		// with an objective test rather than the model's word. With no criteria the
		// check is empty and Done proceeds exactly as before, so mandates that never
		// adopt Success are untouched — including any in-flight task, whose replay is
		// therefore unchanged.
		if unmet := checkSuccess(task.Mandate.Success, state.World); len(unmet) > 0 {
			note := "done rejected: success criteria unmet: " + describeDiscrepancies(unmet)
			if err := a.recordAndSave(ctx, task.ID, state, Event{
				ID:   eventOperationID(task.ID, wake, "done_rejected"),
				Kind: EventLoopNote,
				Wake: wake,
				Loop: &ledger.LoopEvent{Code: "done_rejected", Detail: note},
				Note: note,
			}); err != nil {
				return nil, Trigger{}, err
			}
			out, err := a.finish(ctx, task.ID, state, StatusFailed, note)
			if err != nil {
				return nil, Trigger{}, err
			}
			return &out, Trigger{}, nil
		}
		out, err := a.finish(ctx, task.ID, state, StatusDone, outcomeSummary(StatusDone))
		if err != nil {
			return nil, Trigger{}, err
		}
		return &out, Trigger{}, nil

	case DirectiveFail:
		// A decided business failure: the planner reached the goal's negation (couldn't
		// do it), which is terminal and distinct from Done. It lands in StatusFailed so
		// no consumer reads it as success. The projected summary is runtime-authored:
		// the model declares the outcome, it does not narrate it to the person. Its
		// own words survive in the inference entry that produced the finish, for audit.
		out, err := a.finish(ctx, task.ID, state, StatusFailed, outcomeSummary(StatusFailed))
		if err != nil {
			return nil, Trigger{}, err
		}
		return &out, Trigger{}, nil

	case DirectiveSleep:
		if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkSleep}); err != nil {
			return nil, Trigger{}, err
		}
		if _, err := dbos.Sleep(ctx, d.After); err != nil {
			return nil, Trigger{}, fmt.Errorf("agent: sleep: %w", err)
		}
		return nil, Trigger{Kind: TriggerTimer}, nil

	case DirectiveAwait:
		var bound *Continuation
		if len(state.ParkedOn) > 0 {
			bound = continuationByID(state, state.ParkedOn[0])
		}
		if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkAwait, Continuation: bound}); err != nil {
			return nil, Trigger{}, err
		}
		// The task-stable topic (see [AwaitTopic]): distinct from the per-action
		// approval and input topics, so an awaited external event cannot be
		// satisfied by a stale approval and vice versa.
		//
		// The re-park loop ignores the task's own outbound echoing back into the
		// inbox (a forward, a self-cc): it is not a reply and must not wake the task
		// on its own words. It is recognized by matching the inbound message id
		// against an open continuation's outbound receipt — belt-and-braces over the
		// ingress self-author filter — and bounded so a flood of echoes still yields
		// to the planner eventually.
		const maxSelfEchoRepark = 8
		for repark := 0; ; repark++ {
			sig, received, err := a.awaitSignal(ctx, AwaitTopic(task.ID), d.Timeout)
			if err != nil {
				return nil, Trigger{}, err
			}
			if !received {
				// The wait ran out: time, not information, wakes the next turn.
				return nil, Trigger{Kind: TriggerTimer}, nil
			}
			if repark < maxSelfEchoRepark && isSelfEcho(state, sig) {
				if err := a.recordUnmatchedEvent(ctx, task, state, wake, repark, "self_echo"); err != nil {
					return nil, Trigger{}, err
				}
				continue
			}
			// A real inbound event satisfies the bound continuations — the only ones
			// this wait could be fulfilled by — and wakes the planner with it.
			satisfyBound(state, sig)
			satisfyDecisions(state, sig)
			state.ParkedOn = nil
			foldOperationOutcome(state, sig)
			ev := Event{
				ID:   eventOperationID(task.ID, wake, "await_signal"),
				Kind: EventLoopNote,
				Wake: wake,
				Loop: &ledger.LoopEvent{Code: "await_signal", Detail: describeSignal(sig)},
				Note: describeSignal(sig),
			}
			if err := a.recordAndSave(ctx, task.ID, state, ev); err != nil {
				return nil, Trigger{}, err
			}
			if state.OperationFailures >= a.cfg.MaxPlanFailures {
				out, err := a.finish(ctx, task.ID, state, StatusPaused,
					fmt.Sprintf("%d operations in a row ended without success; needs attention", state.OperationFailures))
				if err != nil {
					return nil, Trigger{}, err
				}
				return &out, Trigger{}, nil
			}
			return nil, Trigger{Kind: TriggerEvent, Signal: &sig}, nil
		}

	case DirectiveRequestInput:
		return a.requestInput(ctx, task, state, d, wake)

	default: // DirectiveContinue and the zero value both mean "re-plan now".
		return nil, Trigger{Kind: TriggerContinue}, nil
	}
}

// requestInput carries out a DirectiveRequestInput: notify the human what is needed
// (with the resume topic so the application can wake this run the instant the input
// arrives), then durably await. The answer itself never flows through here — see the
// [InputRequest] contract. A wait nobody satisfies ends the run as StatusPaused,
// resumable, because "the user hasn't answered yet" is not a failure.
func (a *Agent) requestInput(ctx dbos.Context, task Task, state *State, d Directive, wake int) (*Outcome, Trigger, error) {
	var req InputRequest
	if d.Input != nil {
		req = *d.Input
	}
	// An input request the human cannot answer is a dead end: the planner may ask
	// in prose ("what number should I share?") without naming a field, which would
	// notify with nothing to type into. Guarantee one free-text field so every
	// request is answerable and the answer lands under a stable name the resume can
	// key on. A planner that names its own fields keeps them untouched.
	if len(req.Fields) == 0 {
		req.Fields = []InputField{{Name: "response", Label: "Your response", Kind: InputText}}
	}
	topic := inputTopic(task.ID, wake)
	now, err := a.clockNow(ctx)
	if err != nil {
		return nil, Trigger{}, err
	}
	if err := a.notifyInput(ctx, task, req, topic, now); err != nil {
		return nil, Trigger{}, err
	}
	if err := a.observe(ctx, task.ID, WakeEvent{Kind: WakeParked, Park: ParkInput}); err != nil {
		return nil, Trigger{}, err
	}
	sig, received, err := a.awaitSignal(ctx, topic, req.Timeout)
	if err != nil {
		return nil, Trigger{}, err
	}
	if !received {
		out, err := a.finish(ctx, task.ID, state, StatusPaused, "awaiting user input; timed out")
		if err != nil {
			return nil, Trigger{}, err
		}
		return &out, Trigger{}, nil
	}
	// A value the person supplied for a non-secret field is theirs to state back
	// out. Record it as a principal-sourced world fact so the next plan both SEES
	// it (the compiler renders world facts) and may STATE it — the principal-claim
	// guard backs a user_input fact. A password never rides the Signal; it stays in
	// the encrypted one-shot store and reaches only the execution boundary.
	if err := a.recordSuppliedInputs(ctx, task, state, req, sig, wake); err != nil {
		return nil, Trigger{}, err
	}
	return nil, Trigger{Kind: TriggerInput, Signal: &sig}, nil
}

// recordSuppliedInputs turns the non-secret values a human entered for an input
// request into principal-sourced world facts. Provenance is user_input, which
// [shadway.IsPrincipalTrusted] backs, so the resumed plan may state the value to
// an outside party (a phone number to share) without the principal-claim guard
// escalating it — while an invented value, with no such fact behind it, still
// escalates. The claim id is deterministic in the wake, so a crash replay of this
// durable step re-adds the same claim idempotently rather than duplicating it.
func (a *Agent) recordSuppliedInputs(ctx dbos.Context, task Task, state *State, req InputRequest, sig Signal, wake int) error {
	values, ok := sig.Data["inputs"].(map[string]any)
	if !ok || len(values) == 0 {
		return nil
	}
	now, err := a.clockNow(ctx)
	if err != nil {
		return err
	}
	for _, f := range req.Fields {
		// Only a plain-text detail is a fact the principal may state back out. A
		// code, a link, or a password is a secret for the agent's OWN channel use
		// (a login, an OTP entry); it must never become durable, model-visible world
		// state — it stays on the encrypted one-shot InputRef path, consumed only at
		// the execution boundary. Allowlist, not denylist: an undeclared or unknown
		// kind is not promoted.
		if f.Kind != InputText {
			continue
		}
		text, ok := values[f.Name].(string)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		if err := state.World.AddClaim(Claim{
			ID:         fmt.Sprintf("user_input:%s:%d:%s", task.ID, wake, f.Name),
			Key:        "user_input." + f.Name,
			Value:      text,
			Origin:     ClaimAsserted,
			State:      ClaimUnverified,
			Provenance: []shadway.ProvenanceRef{{Kind: shadway.ProvenanceUserInput, Ref: f.Name}},
			ObservedAt: now,
		}); err != nil {
			return fmt.Errorf("agent: record supplied input %q: %w", f.Name, err)
		}
	}
	return a.recordProtectedInputs(task.ID, state, sig, wake, now)
}

// recordProtectedInputs records the protected answers a human supplied as masked,
// principal-sourced world facts. The resolving service vaulted each value under
// the principal's subject and put only a reference on the Signal:
// Data["protected"][field] = {alias, masked, slot}. Here that becomes a claim
// keyed "protected.<slot>" whose Value is the masked form the model may reason
// over, and whose provenance is [profile] with the alias as its ref — the first
// producer of [shadway.ProvenanceProfile]. The alias is the only handle the model
// gets; disclosing the underlying value to a sink is a separate governed action.
func (a *Agent) recordProtectedInputs(taskID string, state *State, sig Signal, wake int, now time.Time) error {
	protected, ok := sig.Data["protected"].(map[string]any)
	if !ok || len(protected) == 0 {
		return nil
	}
	// A stable field order keeps the claim ids and any downstream digest
	// replay-deterministic; ranging a map directly would not.
	fields := make([]string, 0, len(protected))
	for field := range protected {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	for _, field := range fields {
		ref, ok := protected[field].(map[string]any)
		if !ok {
			continue
		}
		alias, _ := ref["alias"].(string)
		slot, _ := ref["slot"].(string)
		masked, _ := ref["masked"].(string)
		if alias == "" || slot == "" {
			continue
		}
		if err := state.World.AddClaim(Claim{
			ID:         fmt.Sprintf("protected_input:%s:%d:%s", taskID, wake, field),
			Key:        "protected." + slot,
			Value:      masked,
			Origin:     ClaimAsserted,
			State:      ClaimUnverified,
			Provenance: []shadway.ProvenanceRef{{Kind: shadway.ProvenanceProfile, Ref: alias}},
			ObservedAt: now,
		}); err != nil {
			return fmt.Errorf("agent: record protected input %q: %w", field, err)
		}
	}
	return nil
}

// notifyInput reaches the human when the task needs something only they can
// provide. The notification carries the request's prompt and field descriptions
// plus the routing (workflow, topic) the application needs to resume this run —
// and, per the [InputRequest] contract, never the answer.
func (a *Agent) notifyInput(ctx dbos.Context, task Task, req InputRequest, topic string, requestedAt time.Time) error {
	body := req.Prompt
	if body == "" {
		body = fmt.Sprintf("Your %s task needs a quick step from you.", task.Family)
	}
	meta := map[string]string{
		"kind":         "input_request",
		"task_id":      task.ID,
		"workflow_id":  task.ID,
		"resume_topic": topic,
	}
	fieldsJSON, err := json.Marshal(req.Fields)
	if err != nil {
		return fmt.Errorf("agent: marshal input fields: %w", err)
	}
	arguments := map[string]any{"fields": req.Fields}
	if len(req.Choices) > 0 {
		arguments["choices"] = req.Choices
		choicesJSON, err := json.Marshal(req.Choices)
		if err != nil {
			return fmt.Errorf("agent: marshal input choices: %w", err)
		}
		meta["input_choices"] = string(choicesJSON)
	}
	publicAction, err := json.Marshal(struct {
		Arguments   map[string]any `json:"arguments"`
		Capability  string         `json:"capability"`
		Consequence string         `json:"consequence"`
	}{
		Arguments:   arguments,
		Capability:  "input.provide",
		Consequence: body,
	})
	if err != nil {
		return fmt.Errorf("agent: marshal input action: %w", err)
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = a.cfg.ApprovalTimeout
	}
	meta["input_fields"] = string(fieldsJSON)
	meta["action"] = string(publicAction)
	meta["action_digest"] = fmt.Sprintf("%x", sha256.Sum256(publicAction))
	meta["requested_at"] = requestedAt.UTC().Format(time.RFC3339Nano)
	meta["expires_at"] = requestedAt.Add(timeout).UTC().Format(time.RFC3339Nano)
	if len(req.Fields) > 0 {
		meta["field_name"] = req.Fields[0].Name
		meta["field_label"] = req.Fields[0].Label
		meta["field_kind"] = string(req.Fields[0].Kind)
	}
	n := shadway.Notification{
		IdempotencyKey: notificationOperationID(task.ID, topic),
		Channel:        "sms",
		Body:           body,
		Meta:           meta,
	}
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.Notifier.Notify(c, n)
	}); err != nil {
		return fmt.Errorf("agent: notify input request: %w", err)
	}
	return nil
}

// approvalRaceGrace bounds how long the loop waits to collect a human answer
// that reached the hosted request just before its no-answer rule did. The
// answer is committed before its wake is sent, so it arrives within moments.
const approvalRaceGrace = time.Minute

// approvalWait is how a paused action's wait for a person ended.
type approvalWait struct {
	sig      Signal
	received bool
	// skipped is true when nobody answered and the route's no-answer rule
	// skipped the action.
	skipped bool
	// waited is how long the request stood open when the wait ended without
	// an answer.
	waited time.Duration
}

// awaitApproval waits for the human decision on a paused action. An unrouted
// pause, or a route without a no-answer rule, waits once for timeout exactly
// as before routing existed. A routed pause then applies its rule: "wait"
// extends the request in timeout windows up to the mandate's authority cutoff;
// "skip" and "fallback" close it as skipped. Each rule is applied through the
// hosted request first, so a human answer that won the race is honored rather
// than overwritten.
func (a *Agent) awaitApproval(
	ctx dbos.Context,
	task Task,
	topic string,
	pausedAt time.Time,
	timeout time.Duration,
	route shadway.ApprovalRoute,
	routed bool,
) (approvalWait, error) {
	sig, received, err := a.awaitSignal(ctx, topic, timeout)
	if err != nil || received {
		return approvalWait{sig: sig, received: received}, err
	}
	w := approvalWait{waited: timeout}
	observer, ok := a.deps.ApprovalObserver.(ApprovalRouteObserver)
	if !routed || !ok || route.OnTimeout == "" {
		return w, nil
	}
	key := notificationOperationID(task.ID, topic)
	switch route.OnTimeout {
	case shadway.OnTimeoutWait:
		deadline := pausedAt.Add(timeout)
		for deadline.Before(task.Mandate.ExpiresAt) {
			until := deadline.Add(timeout)
			if until.After(task.Mandate.ExpiresAt) {
				until = task.Mandate.ExpiresAt
			}
			state, err := stringStep(ctx, func(c context.Context) (string, error) {
				return observer.ExtendApproval(c, key, until)
			})
			if err != nil {
				return approvalWait{}, fmt.Errorf("agent: extend approval: %w", err)
			}
			if state != ApprovalStatePending {
				return a.collectRacedAnswer(ctx, topic, state, w)
			}
			sig, received, err := a.awaitSignal(ctx, topic, until.Sub(deadline))
			if err != nil {
				return approvalWait{}, err
			}
			if received {
				return approvalWait{sig: sig, received: true}, nil
			}
			w.waited = until.Sub(pausedAt)
			deadline = until
		}
		// Past the authority cutoff no answer could authorize the action; the
		// request expires and the task pauses as an unrouted one would.
		return w, nil
	case shadway.OnTimeoutSkip, shadway.OnTimeoutFallback:
		at := pausedAt.Add(timeout)
		state, err := stringStep(ctx, func(c context.Context) (string, error) {
			return observer.SkipApproval(c, key, at)
		})
		if err != nil {
			return approvalWait{}, fmt.Errorf("agent: skip approval: %w", err)
		}
		if state == ApprovalStateSkipped {
			w.skipped = true
			return w, nil
		}
		return a.collectRacedAnswer(ctx, topic, state, w)
	}
	return w, nil
}

// collectRacedAnswer picks up the answer a person gave just before the
// no-answer rule applied. A request closed any other way (canceled, or never
// answered) leaves the wait unanswered.
func (a *Agent) collectRacedAnswer(ctx dbos.Context, topic, state string, w approvalWait) (approvalWait, error) {
	if state != ApprovalStateApproved && state != ApprovalStateRejected {
		return w, nil
	}
	sig, received, err := a.awaitSignal(ctx, topic, approvalRaceGrace)
	if err != nil {
		return approvalWait{}, err
	}
	if !received {
		return w, nil
	}
	return approvalWait{sig: sig, received: true}, nil
}

// consequenceLevel is the level an action's approval is routed by. An action
// the runtime never assessed has no level and routes as the least severe.
func consequenceLevel(action shadway.Action) shadway.ConsequenceLevel {
	if action.Consequence == nil {
		return ""
	}
	return action.Consequence.Level
}

// awaitSignal blocks the workflow durably until a [Signal] arrives on topic or
// the timeout elapses. A timeout is reported as (zero, false, nil) — a normal
// "no one answered" outcome, distinct from an infrastructure error, which is
// returned. timeout <= 0 uses the configured default.
func (a *Agent) awaitSignal(ctx dbos.Context, topic string, timeout time.Duration) (Signal, bool, error) {
	if timeout <= 0 {
		timeout = a.cfg.ApprovalTimeout
	}
	sig, err := dbos.Recv[Signal](ctx, topic, timeout)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return Signal{}, false, nil
		}
		return Signal{}, false, fmt.Errorf("agent: await signal on %q: %w", topic, err)
	}
	return sig, true, nil
}

// approvalQuestion is what the person approving reads: the action and who it
// reaches when the SDK can word it, else the action's name and the job.
func approvalQuestion(action shadway.Action, task Task) string {
	if q := shadway.ActionQuestion(action); q != "" {
		return q
	}
	return fmt.Sprintf("Approval needed to %s for your %s job.", action.Name, task.Family)
}

// notifyApproval reaches the human out of band when the gateway pauses an action.
// The SDK holds no recipient PII; the application's Notifier resolves who to
// reach from the task ID. The resume topic and workflow ID travel in the
// notification so the approval endpoint can deliver the answer back to exactly
// this waiting run.
func (a *Agent) notifyApproval(
	ctx dbos.Context,
	task Task,
	action shadway.Action,
	decision shadway.Decision,
	topic string,
	requestedAt time.Time,
	timeout time.Duration,
	route shadway.ApprovalRoute,
	routed bool,
) error {
	arguments := make(map[string]any, len(action.Params))
	for key, value := range action.Params {
		label, labelled := action.ParamLabels[key]
		if labelled && label.Normalized().Confidentiality != shadway.ConfidentialityPublic {
			arguments[key] = "[redacted]"
			continue
		}
		arguments[key] = value
	}
	publicAction, err := json.Marshal(struct {
		Arguments   map[string]any `json:"arguments"`
		Capability  string         `json:"capability"`
		Consequence string         `json:"consequence"`
	}{
		Arguments:   arguments,
		Capability:  action.Name,
		Consequence: decision.Reason,
	})
	if err != nil {
		return fmt.Errorf("agent: marshal approval action: %w", err)
	}
	expiresAt := requestedAt.Add(timeout)
	protectedDisclosures, err := json.Marshal(action.PendingProtectedDisclosures)
	if err != nil {
		return fmt.Errorf("agent: marshal pending protected disclosures: %w", err)
	}
	n := shadway.Notification{
		IdempotencyKey: notificationOperationID(task.ID, topic),
		Channel:        "sms",
		Body:           approvalQuestion(action, task),
		Meta: map[string]string{
			"task_id":       task.ID,
			"workflow_id":   task.ID,
			"resume_topic":  topic,
			"reason":        decision.Reason,
			"action":        string(publicAction),
			"action_digest": ActionDigest(action),
			"requested_at":  requestedAt.UTC().Format(time.RFC3339Nano),
			"expires_at":    expiresAt.UTC().Format(time.RFC3339Nano),
		},
	}
	if len(action.PendingProtectedDisclosures) > 0 {
		n.Meta["protected_disclosures"] = string(protectedDisclosures)
	}
	if routed {
		// The route travels with the request so the application asks exactly
		// the people the signed mandate names, and no one else.
		rawRoute, err := json.Marshal(route)
		if err != nil {
			return fmt.Errorf("agent: marshal approval route: %w", err)
		}
		n.Meta["route"] = string(rawRoute)
	}
	if len(action.Audience) > 0 {
		// Who the action reaches, so the application can tell which approvals
		// concern the same counterparty. Never a planner input.
		audience, err := json.Marshal(action.Audience)
		if err != nil {
			return fmt.Errorf("agent: marshal approval audience: %w", err)
		}
		n.Meta["audience"] = string(audience)
	}
	if len(action.BlockedProtectedDisclosures) > 0 {
		blocked, err := json.Marshal(action.BlockedProtectedDisclosures)
		if err != nil {
			return fmt.Errorf("agent: marshal blocked protected disclosures: %w", err)
		}
		// The person is not approving a disclosure here. They are deciding whether
		// the action should run at all without a value this sink cannot protect, so
		// they need to see which values are missing and why.
		n.Meta["blocked_protected_disclosures"] = string(blocked)
	}
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.Notifier.Notify(c, n)
	}); err != nil {
		return fmt.Errorf("agent: notify approval: %w", err)
	}
	return nil
}

// ActionDigest is the stable fingerprint that binds a human decision to the exact
// action it authorizes. The loop, the operation-invocation authorizer, and the
// approver all compute it the same way, so an approval can never apply to an
// action whose shape has drifted since it was raised.
func ActionDigest(action shadway.Action) string {
	raw, err := json.Marshal(action)
	if err != nil {
		// Valid planner actions are JSON. A custom planner that violates that
		// contract receives a sentinel no hosted approval can successfully bind.
		return "invalid"
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// recordAndSave appends the event to history, records it durably, and persists
// state — the loop's memory and the outside world's view, updated together after
// each action.
func (a *Agent) recordAndSave(ctx dbos.Context, taskID string, state *State, ev Event) error {
	return a.recordAndRemember(ctx, taskID, state, ev, ev)
}

// recordAndRemember is recordAndSave with distinct shapes for the two
// destinations: recorded goes to the Recorder (the ledger), remembered into
// State.History (the replay checkpoint and the prompt's transcript). They are
// the same event except when part of it should be kept but never re-read.
func (a *Agent) recordAndRemember(ctx dbos.Context, taskID string, state *State, recorded, remembered Event) error {
	if recorded.ID == "" || recorded.ID != remembered.ID {
		return fmt.Errorf("agent: record event: deterministic event ID is required")
	}
	state.History = append(state.History, remembered)
	reduce(state, remembered)
	trimHistory(state)
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.Recorder.Record(c, taskID, recorded)
	}); err != nil {
		return fmt.Errorf("agent: record event: %w", err)
	}
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.Store.SaveState(c, taskID, *state)
	}); err != nil {
		return fmt.Errorf("agent: save state: %w", err)
	}
	return nil
}

// outcomeSummary is the runtime-authored terminal summary the person sees. It is
// deliberately plain and derived only from the terminal status — never the
// model's prose. What the run actually did was reported along the way by the
// per-action progress events (see the WakeProgress emitted in act); the terminal
// line states the outcome, and cannot assert anything that did not happen.
func outcomeSummary(status Status) string {
	switch status {
	case StatusDone:
		return "Completed."
	case StatusFailed:
		return "Could not complete the task."
	default:
		return ""
	}
}

// finish sets the terminal status, persists it, and returns the outcome.
func (a *Agent) finish(ctx dbos.Context, taskID string, state *State, status Status, summary string) (Outcome, error) {
	state.Status = status
	state.Outcome = summary
	// The run is ending for good, so cancel any operation still driving on its
	// behalf: no parent will be here to receive its wakes. A paused run is
	// deliberately excluded because it is resumable, and its operations should
	// keep running until a human decides. The call is best-effort and idempotent;
	// the loop driver's own live authority check is the safety backstop, this is
	// the latency path that stops it before its next effect.
	if a.deps.Operations != nil && status != StatusPaused && len(state.Operations) > 0 {
		if err := voidStep(ctx, func(c context.Context) error {
			return a.deps.Operations.CancelAll(c, taskID, "task "+string(status))
		}); err != nil {
			return Outcome{}, fmt.Errorf("agent: cancel operations on finish: %w", err)
		}
	}
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.Store.SaveState(c, taskID, *state)
	}); err != nil {
		return Outcome{}, fmt.Errorf("agent: save final state: %w", err)
	}
	// The run is over. Reported after the terminal state is persisted, so an
	// observer never learns a run finished before its final state is durable.
	if err := a.observe(ctx, taskID, WakeEvent{Kind: WakeFinished, Status: status, Summary: summary}); err != nil {
		return Outcome{}, err
	}
	return Outcome{Status: status, Summary: summary}, nil
}

// observe reports a lifecycle transition to the WakeObserver when one is wired.
// It runs inside a step so it records and replays like any other; a nil observer
// adds no step, leaving replay identical to before the seam existed.
func (a *Agent) observe(ctx dbos.Context, taskID string, ev WakeEvent) error {
	if a.deps.WakeObserver == nil {
		return nil
	}
	if err := voidStep(ctx, func(c context.Context) error {
		return a.deps.WakeObserver.Observe(c, taskID, ev)
	}); err != nil {
		return fmt.Errorf("agent: observe %s: %w", ev.Kind, err)
	}
	return nil
}

// voidStep runs a side-effecting dependency call that returns no value as a DBOS
// step, so it is recorded and replayed like any other step.
func stringStep(ctx dbos.Context, fn func(context.Context) (string, error)) (string, error) {
	return dbos.RunAsStep(ctx, fn)
}

func voidStep(ctx dbos.Context, fn func(context.Context) error) error {
	_, err := dbos.RunAsStep(ctx, func(c context.Context) (struct{}, error) {
		return struct{}{}, fn(c)
	})
	return err
}

// signalTopic derives the deterministic topic a paused action waits on. Including
// the wake and action index makes each pause point unique, so an approval for one
// pause cannot satisfy a later one.
func signalTopic(taskID string, wake, idx int) string {
	return fmt.Sprintf("approval:%s:%d:%d", taskID, wake, idx)
}

// AwaitTopic derives the deterministic topic a DirectiveAwait waits on. It is
// TASK-stable — no wake number — because the waker is an outside system (the
// ingress router, on a webhook) that cannot know how many times the loop has
// woken; taskID alone is what both sides can compute independently.
//
// Wake-scoped uniqueness exists to protect approvals and input requests, which
// answer one specific question and keep their per-wake topics below. An await
// is the opposite: "wake me when anything new happens". Stability has a second
// consequence DBOS gives for free: a signal sent while the task is NOT parked
// is buffered and satisfies the next await instantly, so an event that lands
// just before the loop parks is never missed. The flip side is that an await
// may be satisfied by an event other than the one the planner had in mind —
// events are assertions, and the planner must read what actually arrived (from
// the recorded history entry) rather than assume, re-awaiting if it is not
// what it needs.
//
// Changing this derivation changes the replay of any in-flight awaiting task:
// ship it with an AppVersion bump.
func AwaitTopic(taskID string) string {
	return "await:" + taskID
}

// SignalConfigurationChanged is the event kind that wakes a task when the
// person changes its instructions. It is a wire contract with the application,
// which raises it; the new instructions arrive with the reloaded task.
const SignalConfigurationChanged = "mandate.configured"

// EventSignal wraps an external event into the [Signal] delivered on the
// task's await topic. It is the single encoding both sides of the wake agree
// on: the ingress router calls this to build the message, and the loop's
// describeSignal reads the same keys back out. The signal is persisted by
// DBOS, so it carries the event's already-compact fields and never a secret.
func EventSignal(ev shadway.ExternalEvent) Signal {
	data := map[string]any{
		"kind":       ev.Kind,
		"capability": ev.Capability,
	}
	if ev.CorrelationKey != "" {
		data["correlation_key"] = ev.CorrelationKey
	}
	if len(ev.Payload) > 0 {
		data["payload"] = ev.Payload
	}
	if ev.Proof != "" {
		data["proof"] = ev.Proof
	}
	return Signal{Data: data}
}

// describeSignal renders a received await signal as the history note the next
// prompt carries. For an event signal (see [EventSignal]) that is the kind plus
// the payload, JSON-compact and clipped — the planner needs the content of "the
// supplier replied", not an unbounded document; the full event stays durable in
// the app's event record. A bare ping (no event data) is still noted, so the
// planner knows the wait ended without assuming why.
func describeSignal(sig Signal) string {
	kind, _ := sig.Data["kind"].(string)
	if kind == "" {
		note := "await signal received"
		if sig.Note != "" {
			note += ": " + sig.Note
		}
		return note
	}
	var b strings.Builder
	fmt.Fprintf(&b, "external event: %s", kind)
	if key, _ := sig.Data["correlation_key"].(string); key != "" {
		fmt.Fprintf(&b, " (%s)", key)
	}
	if payload, ok := sig.Data["payload"]; ok {
		if raw, err := json.Marshal(payload); err == nil {
			b.WriteString(" ")
			b.Write(clip(raw, maxEventNoteBytes))
		}
	}
	return b.String()
}

// maxEventNoteBytes bounds how much event payload rides into a history note —
// and therefore into every subsequent prompt until Phase 3's context compiler
// manages history properly. Big enough for a status object or a short reply,
// small enough that one verbose webhook cannot flood the context.
const maxEventNoteBytes = 2048

// clip truncates b to at most n bytes with a marker, leaving it valid enough
// for a model to read; it is display bounding, not parsing.
func clip(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	end := n
	for end > 0 && !utf8.RuneStart(b[end]) {
		end--
	}
	return slices.Concat(b[:end], []byte("…(truncated)"))
}

// inputTopic derives the deterministic topic a DirectiveRequestInput waits on. Its
// own namespace keeps a user-input ping from satisfying an approval or a generic
// await, and vice versa.
func inputTopic(taskID string, wake int) string {
	return fmt.Sprintf("input:%s:%d", taskID, wake)
}

// patchAdmissionGateWait names the DBOS patch that guards the gate-side durable
// wait, so a workflow from before the wait shipped recovers on its old path. The
// effect-side wait needs no patch: its steps are appended after the replay
// frontier, never inserted into a recorded history.
const patchAdmissionGateWait = "admission-gate-wait"

// admitTopic derives the deterministic topic a platform-admission park waits on.
// Its own namespace keeps an early admission-change signal (Phase 7) from being
// satisfied by a stale approval or input ping, and vice versa. It is wake- and
// action-scoped like the approval topic, because a park answers one specific
// action's admission, not "wake me on anything". kind separates the two admission
// points of one action: the gateway temporal denial waited out before execution,
// and the effect-layer deferral waited out during it. A single action can park at
// both (a rate window clears, then a capacity pool is full), so they must not share
// a topic or ledger identity.
func admitTopic(kind, taskID string, wake, idx int) string {
	return fmt.Sprintf("admit:%s:%s:%d:%d", kind, taskID, wake, idx)
}

// EffectAdmitTopic is the topic an effect-layer admission park waits on, derived
// from the effect's durable operation id. The early-wake service knows only that id
// (it reads it from the admission_waits registry) and must compute the identical
// topic to signal the exact parked run, so this is exported and is the one topic
// derivation shared across the module boundary. Re-parks of one effect share it,
// which is correct: they re-admit the same logical effect. Distinct effects have
// distinct operation ids, so their parks never cross. The retry_at timeout each
// park also carries remains the correctness backstop; an early wake only shortens
// it.
func EffectAdmitTopic(operationID string) string {
	return "admit:effect:" + operationID
}

// admissionWait is how long one park sleeps: the time until the window reopens,
// floored so a just-opened window cannot spin the re-admit loop, plus a small
// deterministic jitter. The jitter spreads a herd of waiters that one capacity
// change would otherwise wake in lockstep; it is derived from the park's
// coordinates rather than a clock or RNG so replay reproduces the same timeout.
func admissionWait(retryAt, now time.Time, floor time.Duration, kind, taskID string, wake, idx, park int) time.Duration {
	wait := retryAt.Sub(now)
	if wait < floor {
		wait = floor
	}
	seed := uint32(len(kind))
	for i := range len(kind) {
		seed = seed*31 + uint32(kind[i])
	}
	for i := range len(taskID) {
		seed = seed*31 + uint32(taskID[i])
	}
	seed = seed*31 + uint32(wake)*131 + uint32(idx)*17 + uint32(park)
	return wait + time.Duration(seed%250)*time.Millisecond
}

// admissionDeferEventID is the deterministic identity of the nth admission park of
// the action at (wake, idx), so each park ledgers a distinct entry and a replay
// recomputes the same id. kind keeps the gateway and effect-layer parks of one
// action from colliding.
func admissionDeferEventID(kind, taskID string, wake, idx, park int) string {
	return fmt.Sprintf("defer:%s:%d:%s:%d:%d:%d", kind, len(taskID), taskID, wake, idx, park)
}

// executionKey derives the deterministic idempotency token for the action at
// (wake, idx) of a task's run. It is a pure function of coordinates the workflow
// reproduces exactly on replay, so the same action attempt always yields the same
// key — which is what lets a channel dedupe a re-invoked external effect after a
// crash. Distinct (wake, idx) actions get distinct keys, so two legitimately
// different attempts are never conflated.
func executionKey(taskID string, wake, idx int) string {
	return fmt.Sprintf("exec:%s:%d:%d", taskID, wake, idx)
}

func actionEventID(taskID string, wake, idx int, phase string) string {
	return fmt.Sprintf("event:%d:%s:%d:%d:%s", len(taskID), taskID, wake, idx, phase)
}

// continuationID is the deterministic identity of the nth continuation an
// action at (wake, idx) opened, so a replay recomputes the same id.
func continuationID(taskID string, wake, idx, n int) string {
	return fmt.Sprintf("cont:%d:%s:%d:%d:%d", len(taskID), taskID, wake, idx, n)
}

func eventOperationID(taskID string, wake int, kind string) string {
	return fmt.Sprintf("event:%d:%s:%d:%s", len(taskID), taskID, wake, kind)
}

// inferenceOperationID identifies one model call: attempt-qualified, so each
// call within a wake is its own durable, idempotent record.
func inferenceOperationID(taskID string, wake, attempt int) string {
	return fmt.Sprintf("inference:%d:%s:%d:%d", len(taskID), taskID, wake, attempt)
}

func notificationOperationID(taskID, topic string) string {
	return fmt.Sprintf("notify:%d:%s:%s", len(taskID), taskID, topic)
}
