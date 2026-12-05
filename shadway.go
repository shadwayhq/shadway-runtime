// Package shadway is the vendor- and domain-neutral core for long-lived
// agentic tasks: tasks that unfold over hours, days, or weeks across calls,
// portals, emails, and waiting.
//
// # The invariant this package exists to enforce
//
// The LLM proposes actions; a deterministic policy gateway disposes; and
// credentials live with the executing channel, never with the model. Concretely:
// the agent loop emits [Action]s, the [gateway] evaluates each against a signed
// [Mandate] and returns a [Decision], and only an allowed action reaches a
// [Channel] — which receives the [Credentials] the model never sees. Every step
// is recorded in an append-only, hash-chained [LedgerEntry] that doubles as the
// audit trail, the billing meter, and (later) the training corpus.
//
// # Why the contracts live here and the logic lives in subpackages
//
// This root package is deliberately nouns-only: the value types that cross every
// boundary ([Action], [Decision], [Mandate], [Grant], [Credentials], [Result],
// [LedgerEntry]) and the small set of ports every deployment must inject
// ([Clock], [Signer], [Notifier], [Channel]; the model port is the agent
// package's Planner). The verbs — the
// gateway evaluator, the ledger's hash chain, the scheduler's durable loop —
// live in subpackages that import this one. Keeping the shared types in a single
// leaf package is what lets those subpackages depend on each other's data
// without import cycles, and lets the application import one path for the whole
// vocabulary.
//
// Persistence is intentionally NOT a port here. A single god-[Store] would force
// every component to depend on methods it never calls; instead each subpackage
// (and the app) declares the narrow repository interface it actually needs, at
// the point of use. Interface segregation over a central data-access seam.
//
// # Trust boundary
//
// Nothing in this module trusts the model. [Action].Reason is the model's own
// narration — it is recorded for audit and never consulted by the gateway. All
// authority derives from the signed [Mandate]; all enforcement is pure functions
// over it. A compromised or hallucinating model can only ever propose; it cannot
// widen its own authority, and it cannot touch a credential.
package shadway

import (
	"context"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Verdict is the gateway's ruling on a proposed [Action]. It is a closed set:
// the evaluator returns exactly one, and the caller must handle all three.
type Verdict int

const (
	// Deny is the safe default. An action that matches no allow rule, matches a
	// deny rule, exceeds a limit, or rides an expired mandate is denied. When the
	// evaluator cannot reach a positive Allow it returns Deny — fail closed.
	Deny Verdict = iota
	// Allow permits the action to proceed to its channel with credentials.
	Allow
	// Pause halts and escalates to a human (the approval path) rather than
	// deciding autonomously. It is the mandate's chosen response at a boundary it
	// declared as "ask, don't guess" — e.g. an unexpected retention offer, or a
	// spend just over a soft limit. Pause is not failure; it is the product's
	// "one quick step" moment.
	Pause
)

func (v Verdict) String() string {
	switch v {
	case Allow:
		return "allow"
	case Pause:
		return "pause"
	default:
		return "deny"
	}
}

// Action is a single effect the LLM proposes on one wake. It is data, not a
// command to obey: it has no authority until the [gateway] returns Allow.
type Action struct {
	// Name identifies the effect within the task family's action vocabulary
	// (e.g. "click_cancel", "submit_otp", "accept_offer"). The gateway matches
	// allow/deny rules against this, never against free text.
	Name string `json:"name"`
	// Params are the concrete arguments (selectors, amounts, field values). The
	// gateway's limit checks read structured values from here (e.g. an amount in
	// minor units under a spend cap); it never parses Reason.
	Params map[string]any `json:"params,omitempty"`
	// ParamLabels is a runtime-owned sidecar keyed by parameter name. Business
	// values stay in Params, preserving provider and SDK response shapes; labels
	// record which external values influenced a consequential effect. The model
	// never authors this map.
	ParamLabels map[string]SecurityLabel `json:"param_labels,omitempty"`
	// Effect is stamped from the registered action specification. Audience is
	// the resolved external recipient set used for confidentiality checks. Both
	// are backend policy inputs, not model arguments.
	Effect   ActionEffect `json:"effect,omitempty"`
	Audience []string     `json:"audience,omitempty"`
	// Execution is stamped from the registered action spec's [ExecutionMode]: it
	// tells the loop whether this action runs inline or places a durable
	// operation. Like Effect, it is backend policy metadata the model never
	// authors. Empty is inline.
	Execution ExecutionMode `json:"execution,omitempty"`
	// RepeatIdentity names the params that make two proposals of this action the
	// same logical attempt, copied from the capability's [RepeatPolicy]. The loop
	// fingerprints repeats by these params alone; empty means every param counts,
	// so two actions that differ anywhere (two payments) never collide. Backend
	// metadata the model never authors.
	RepeatIdentity []string `json:"repeat_identity,omitempty"`
	// Reason is the model's stated rationale. Recorded in the ledger for audit
	// and debugging; NEVER an input to a policy decision. Treating it as one
	// would let the model argue its way past the gateway.
	Reason string `json:"reason,omitempty"`
	// Basis is the assertion ids the model says ground this action, attached
	// through the __shadway tool sidecar. The runtime reads it for sufficiency,
	// provenance, and verifier review — never as authority on its own — and the
	// ActionResolver drops any id the case does not actually hold.
	Basis []string `json:"basis,omitempty"`
	// IssueID ties the action to the case issue it advances, if any. Sidecar
	// metadata, like Basis.
	IssueID string `json:"issue_id,omitempty"`
	// Cites are located citations the model attaches: where in which artifact a
	// claim behind the action is grounded. Provenance for the verifier and an
	// auditor; never a policy input on its own.
	Cites []Cite `json:"cites,omitempty"`
	// InferenceSecurity is the confidentiality boundary of the inference that
	// produced this action — the join of everything the prompt exposed to the
	// model. The planner stamps it; the ActionResolver joins it into every
	// ParamLabel so an outward send influenced by restricted context is caught
	// even when the model leaves that context out of Basis and paraphrases it in
	// prose. The model can never lower it.
	InferenceSecurity InferenceSecurity `json:"inference_security,omitzero"`
	// Consequence is the runtime's assessment of how bad it is if this action is
	// wrong, stamped by the ActionResolver from the action and its registered
	// spec (see AssessConsequence). It is what the execution-requirements policy
	// reads; the model never authors it. Nil when no resolver assessed the action
	// (the legacy path), in which case the requirements layer does not engage.
	Consequence *Consequence `json:"consequence,omitzero"`
	// Judgment is the recorded answer of the runtime's [Judge] about this action
	// (is this sentence a promise, is this click a payment), stamped where model
	// calls are allowed — inside the proposal compiler's durable step — so the
	// workflow body and every replay read the recorded value and never call the
	// model. It can only add reasons to ask. Nil when nothing was judged, which
	// leaves the action's JSON (and every digest over it) exactly as before.
	Judgment *Judgment `json:"judgment,omitzero"`
	// ProtectedDisclosures records the disclosures the resolver authorized for this
	// action's protected params: for each, the param that holds the model's alias
	// and the immutable authorization that governs it. It carries references only,
	// never a value, so the execution boundary can materialize each value from the
	// broker and place it at its sink while every durable copy of the action holds
	// only the alias. Empty for an action with no protected params. The model never
	// authors it, and its presence is what tells the executor a value must be
	// materialized rather than the param taken literally.
	ProtectedDisclosures []ProtectedDisclosure `json:"protected_disclosures,omitempty"`
	// PendingProtectedDisclosures records protected params whose policy requires a
	// one-off human decision. It contains only references and the broker intent,
	// never plaintext. The agent pauses while this is non-empty; an approval swaps
	// these entries for live ProtectedDisclosures before execution.
	PendingProtectedDisclosures []PendingProtectedDisclosure `json:"pending_protected_disclosures,omitempty"`
	// BlockedProtectedDisclosures records aliases the proposal asked to use at a
	// sink that cannot protect them, such as a whole secret spoken over a recorded
	// phone call. The value is never resolved, authorized, or materialized, and no
	// approval can unblock it: the limit is the sink's, not the user's. The agent
	// pauses while this is non-empty so a person decides whether to run the action
	// without the value or handle it another way.
	BlockedProtectedDisclosures []BlockedProtectedDisclosure `json:"blocked_protected_disclosures,omitempty"`
}

// BlockedProtectedDisclosure names one alias a sink cannot carry, and why. It
// holds references and policy only, so it is safe on any durable surface.
type BlockedProtectedDisclosure struct {
	// ParamKey is the action param that named the alias.
	ParamKey string `json:"param_key"`
	// Alias is the task-scoped handle the model passed.
	Alias string `json:"alias"`
	// Sink is where the value would have gone.
	Sink protecteddata.Sink `json:"sink"`
	// Reason is a short, non-sensitive explanation for the person deciding.
	Reason string `json:"reason"`
}

// PendingProtectedDisclosure is a disclosure request awaiting a person's
// decision. Intent is durable because it contains identifiers and routing policy
// only; the protected value remains encrypted in the isolated store.
type PendingProtectedDisclosure struct {
	ParamKey string                         `json:"param_key"`
	Alias    string                         `json:"alias"`
	Intent   protecteddata.DisclosureIntent `json:"intent"`
}

// ProtectedDisclosure binds one of an action's protected params to the broker
// authorization that permits disclosing its value at the action's sink. It is
// the reference the execution boundary follows to materialize the value; it holds
// no value and no ciphertext, only an alias and an authorization id.
type ProtectedDisclosure struct {
	// ParamKey is the action param whose value is the model-facing alias.
	ParamKey string `json:"param_key"`
	// Alias is the task-scoped handle the model passed; it keys Execution.Protected
	// so the channel places the materialized value where the alias stood.
	Alias string `json:"alias"`
	// AuthorizationID is the immutable authorization the broker issued for this
	// disclosure. The executor materializes against it and marks it delivered.
	AuthorizationID string `json:"authorization_id"`
}

// ProposedAction is what a model asked to do, before any runtime layer has
// judged it. It is deliberately not an [Action]: a proposal carries no Effect,
// Audience, Consequence, or labels, and it may be structurally invalid (an
// unknown tool, wrong params, or a name the model failed to emit at all). Only
// a proposal compiler turns a valid proposal into an [Action]; nothing else may
// construct one from model output. That type boundary is what keeps a malformed
// or hallucinated proposal from ever reaching the gateway or an executor.
type ProposedAction struct {
	// Name is the tool the model named. Empty when the model emitted a tool call
	// with no name — kept as a proposal (not dropped) so the preflight can reject
	// it with a reason instead of the planner failing the whole turn.
	Name string `json:"name"`
	// Params are the raw arguments the model supplied, untyped and unvalidated.
	Params map[string]any `json:"params,omitempty"`
	// Basis, IssueID, and Cites are the grounding sidecar the model attached; the
	// compiler carries them onto the resulting Action verbatim.
	Basis   []string `json:"basis,omitempty"`
	IssueID string   `json:"issue_id,omitempty"`
	Cites   []Cite   `json:"cites,omitempty"`
	// InferenceSecurity is the confidentiality boundary of the inference that
	// produced this proposal — the join of everything the prompt exposed to the
	// model. It is the one field the runtime (not the model) stamps on a
	// proposal: the planner sets it from the compiled prompt, and the compiler
	// joins it into every resulting param label so an outward send influenced by
	// restricted context is caught even when the model paraphrases that context
	// in prose. The model can never lower it. Carried here because the compiler
	// runs in its own step and cannot reconstruct the per-wake staging the
	// boundary was computed from.
	InferenceSecurity InferenceSecurity `json:"inference_security,omitzero"`
	// ParseError, when set, records why this proposal could not even be decoded
	// (a malformed arguments blob). A proposal carrying it is always rejected by
	// the preflight; it never reaches the compiler.
	ParseError string `json:"parse_error,omitempty"`
}

// Cite is one located citation a model attaches to an action: the artifact and
// the span within it where a claim behind the action is grounded. It is
// provenance the verifier and an auditor read; it is never an authority input,
// and the runtime does not trust it to prove anything on its own.
type Cite struct {
	ArtifactID string           `json:"artifact_id"`
	Locator    artifact.Locator `json:"locator,omitzero"`
}

// InferenceSecurity is the runtime-computed confidentiality boundary of one
// model inference: the join of every labelled thing the prompt exposed to it —
// brief assertions, staged excerpts, candidate snippets, tool results. It is
// carried on every action the inference produced so the action inherits the
// strictest classification it could have been influenced by. Model-declared
// basis is provenance input only; THIS is the confidentiality boundary, and the
// model can never reduce it.
type InferenceSecurity struct {
	Classification artifact.Classification `json:"classification,omitempty"`
	Audience       []string                `json:"audience,omitempty"`
}

// Capability returns the action's capability namespace: the segment of Name
// before the first '.' ("email.send" → "email", "browser.start_run" →
// "browser"). The namespace is how an action declares which kind of ability
// must carry it out. It is load-bearing twice: a capability-scoped [Mandate]
// authorizes actions only inside its declared namespaces (the gateway's
// no_capability check), and the agent loop routes an allowed action to the
// channel bound to its namespace, with that capability's credential.
//
// A name with no '.' (or with an empty first segment) belongs to no capability
// and returns "". Under a capability-scoped mandate such an action is denied;
// namespacing every action name is the convention.
func (a Action) Capability() string {
	if i := strings.IndexByte(a.Name, '.'); i > 0 {
		return a.Name[:i]
	}
	return ""
}

// Grant binds one capability a task may exercise to the credential that
// capability uses for this task ("browser work uses vault handle X"; "email
// needs no credential"). A task carries one Grant per capability it can act
// through.
//
// A Grant is routing and credential wiring, NOT authority. Authority lives
// only in the signed [Mandate]: its Capabilities list scopes which namespaces
// the task may act in at all, and its rules govern each action. A Grant merely
// says which vault handle the executing channel receives once an action in its
// namespace is already authorized. Grants are chosen by the application at
// issuance; the model sees neither the grant nor the credential behind it, so
// it can never name a credential it should not have.
type Grant struct {
	// Capability is the action-name namespace this grant covers ("browser",
	// "email", "phone") — the value [Action.Capability] returns for the actions
	// it routes.
	Capability string `json:"capability"`
	// CredentialRef is the opaque, task-chosen vault handle resolved just-in-time
	// at execution (see the channel package's Resolver). Empty when the
	// capability needs no credential.
	CredentialRef string `json:"credential_ref,omitempty"`
}

// SourceBinding wires one evidence source instance a task retrieves from to
// the credential the adapter uses. It is routing, not authority: the mandate's
// [SourceGrant] list decides whether a retrieval is allowed, and this decides
// which credential the adapter runs under when it is.
type SourceBinding struct {
	SourceInstanceID string `json:"source_instance_id"`
	// CredentialRef is the opaque, task-chosen vault handle resolved just-in-time
	// inside the retrieval step. Empty when the source needs no credential.
	CredentialRef string `json:"credential_ref,omitempty"`
}

// Decision is the gateway's verdict on one [Action], carrying enough provenance
// to reconstruct why from the ledger alone.
type Decision struct {
	Verdict Verdict `json:"verdict"`
	// Reason names the check that decided (e.g. "mandate_expired",
	// "matched_deny", "no_matching_allow", "limit_exceeded:spend", "boundary").
	// Stable, machine-greppable, not prose.
	Reason string `json:"reason"`
	// Rule is the id of the specific allow/deny/limit rule that fired, when one
	// did. Empty for default-deny. Written to the ledger so an auditor can point
	// at the exact clause of the exact mandate version that governed the action.
	Rule string `json:"rule,omitempty"`
	// MandateVersion is the version the decision was made against, pinned so a
	// later mandate revision cannot retroactively change how this action reads.
	MandateVersion int `json:"mandate_version"`
	// RetryAt is the earliest instant at which a temporary structural denial may
	// be reconsidered. It is populated for quiet-hours and rolling-rate denials,
	// allowing planners to schedule precisely instead of guessing from prose.
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Credentials is opaque secret material handed to a [Channel] at execution time
// and never to the model. The gateway/proxy holds it; the channel uses it; it is
// forwarded and dropped, never logged and never persisted in the clear. The
// concrete shape (session cookie, username/password, OTP) is the channel's
// concern — this type is a sealed envelope to the rest of the system.
type Credentials struct {
	// Ref points at the credential in the app's vault (proxy mode): the channel
	// resolves it just-in-time. Prefer this to inlining Secret.
	Ref string `json:"ref,omitempty"`
	// Secret is inline material for the one-shot case (e.g. an OTP the user just
	// entered). Callers MUST drop it after use and keep it out of logs, ledger
	// data blobs, and error strings.
	Secret string `json:"-"`
}

// Result is a channel's outcome for one action. Structured so the agent loop and
// the ledger both read it without scraping prose.
type Result struct {
	OK bool `json:"ok"`
	// Output is the channel's structured return (confirmation code, new price,
	// extracted fields). Must never contain secrets.
	Output map[string]any `json:"output,omitempty"`
	// OutputLabels is the provider/runtime-owned provenance sidecar for Output.
	// Missing labels on external provider output are filled as untrusted by the
	// proxy before the result re-enters planner context.
	OutputLabels map[string]SecurityLabel `json:"output_labels,omitempty"`
	// Proof points at durable evidence (a recording URL, a screenshot key) for
	// the scoreboard and audit. A pointer, not the artifact.
	Proof string `json:"proof,omitempty"`
	// Err is a stable, classifiable failure code when OK is false (e.g.
	// "interaction_timeout", "auth_failed"), not a raw vendor error string.
	Err string `json:"err,omitempty"`
	// Indeterminate marks a failure whose EFFECT is unknown: the channel cannot
	// say whether the action landed (a timeout after the request was sent, a
	// 5xx, a dropped connection). It is the channel's honest "I don't know",
	// and it is what triggers reconciliation when the capability's binding has
	// a [Reconciler]. A definitive failure (auth rejected, validation error —
	// the effect certainly did not happen) leaves it false. Meaningless when OK
	// is true.
	Indeterminate bool `json:"indeterminate,omitempty"`
	// Artifacts are objects the channel fetched (an attachment, a page, a
	// document) that the runtime must store before this result goes anywhere.
	// They are never serialized: the executor streams each into the artifact
	// store inside the same durable step and replaces it with a handle in
	// Output. A result that reaches the agent loop with Artifacts still set is
	// a wiring bug and fails the step.
	Artifacts []artifact.Pending `json:"-"`
	// CostNanoUSD is what the vendor charged for this call, when it reports
	// one, in nano-USD. Metered by the executor; never trusted for authority.
	CostNanoUSD *int64 `json:"cost_nano_usd,omitempty"`
	// Operation is set only by an [ExecutionOperation] action: it is the receipt
	// for a durable operation the channel placed, not a terminal outcome. OK
	// stays true when placement succeeds; the operation's real result reaches the
	// parent later as a wake. Nil for every inline action.
	Operation *OperationPlacement `json:"operation,omitempty"`
}

// Prompt is the assembled context handed to the model on one wake: the task
// and its mandate, the state so far, and the observations from the last action.
// The app's agent harness builds this; the SDK only defines the shape so the
// LLM port stays vendor-neutral.
type Prompt struct {
	System   string            `json:"system"`
	Messages []Message         `json:"messages"`
	Meta     map[string]string `json:"meta,omitempty"`
	// Security is the confidentiality boundary of everything in this prompt, the
	// join of every labelled thing the compiler put in front of the model. The
	// planner stamps it onto each action it returns as [Action.InferenceSecurity],
	// so the runtime can taint an outward send by the strictest context the model
	// saw. The model never reads or writes it.
	Security InferenceSecurity `json:"security,omitzero"`
}

// Message is one turn in a [Prompt]. Role is "user" | "assistant" | "tool".
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// Cache marks the end of a prefix that stays byte-identical across a task's
	// wakes, so a driver whose vendor takes explicit cache breakpoints can place
	// one here. Drivers with automatic prefix caching ignore it.
	Cache bool `json:"cache,omitempty"`
}

// Notification is an out-of-band message to the human (SMS, email). It exists
// because of Invariant 0: a long-lived task must reach the user when it needs a
// decision or has an outcome, whether or not any client is connected. Never put
// a secret in a Notification.
type Notification struct {
	// IdempotencyKey identifies this logical delivery. Durable workflows execute
	// steps at least once, so a Notifier MUST make repeated Notify calls carrying
	// the same non-empty key produce at most one human-visible notification. The
	// agent package always supplies a deterministic key.
	IdempotencyKey string            `json:"idempotency_key"`
	To             string            `json:"to"`
	Channel        string            `json:"channel"` // "sms" | "email"
	Body           string            `json:"body"`
	Link           string            `json:"link,omitempty"`
	Meta           map[string]string `json:"meta,omitempty"`
}

// --- Injected ports ------------------------------------------------------------
//
// These are the only seams through which vendor- or deployment-specific code
// enters the SDK. The application implements them at its composition root and
// passes concrete values in. The SDK imports none of the implementations, which
// is precisely what the CI import guard protects.

// Clock is injected rather than calling time.Now() directly so that durable
// workflows stay deterministic on replay: a captured timestamp enters through a
// step, and tests can drive time without sleeping.
type Clock interface {
	Now() time.Time
}

// Signer produces and verifies signatures over mandate bytes. Injected so the
// SDK is agnostic to key management (KMS, HSM, local dev key). Verification is
// what makes a mandate tamper-evident: the gateway trusts a mandate only if its
// signature checks out under a known key.
type Signer interface {
	Sign(payload []byte) (sig []byte, keyID string, err error)
	Verify(payload, sig []byte, keyID string) error
}

// Notifier delivers a [Notification] out of band. Injected because reaching the
// user (Telnyx, Resend) is deployment-specific, and because the scheduler must
// be able to notify from inside a durable step without knowing the vendor.
type Notifier interface {
	// Notify delivers n idempotently by n.IdempotencyKey. Implementations MUST
	// persist the first payload and atomically claim the key before invoking a
	// non-idempotent delivery backend; an in-memory check is insufficient across
	// crashes or processes. A retry with the same key MUST NOT replace the first
	// payload. Prefer forwarding the key to a backend that supports idempotency;
	// without that support, an ambiguous send must remain claimed and be
	// reconciled rather than retried into a possible duplicate.
	Notify(ctx context.Context, n Notification) error
}

// The model port lives with the loop that uses it, not here: see the agent
// package's Planner, which turns an assembled [Prompt] into proposed actions
// plus a next-wake directive. The model proposes only; it never executes and
// never sees credentials.

// Authority is the mandate's constraints, carried to the [Channel] so a channel
// that delegates to an AUTONOMOUS sub-agent (a computer-use browser agent, which
// takes many un-observable sub-steps inside one Execute) can bind that agent to the
// same limits the gateway enforces on the coarse action it can see.
//
// This is a deliberate, load-bearing widening of the trust model, and its limits
// must be understood. For a fine-grained channel the gateway is a HARD check: every
// effect is an [Action] it adjudicates. For an autonomous channel, one Execute is an
// entire opaque session; the gateway sees "run the agent", not the individual clicks.
// It therefore cannot hard-block a prohibited sub-step (e.g. a password reset) from
// the outside. Authority is how the mandate still reaches inside: the channel
// forwards these constraints into the sub-agent's own instructions, making it
// defense-in-depth — a forwarded, agent-honored constraint plus post-hoc verification
// of the run's reported outcome — rather than the gateway's pure guarantee. A channel
// MUST forward Prohibitions to any autonomous executor it drives; the alternative is
// a sub-agent acting outside the authority the user granted.
//
// It is policy, not secrets: forwarding it to the credential-holding channel breaks
// no invariant (the model still never sees it and cannot author it).
type Authority struct {
	// Prohibitions are the mandate's absolute "never, in any form" action/behavior
	// names (e.g. "change_password", "add_payment_method"). A channel driving an
	// autonomous agent must translate these into that agent's own guardrails.
	Prohibitions []string `json:"prohibitions,omitempty"`

	// MaxSpendMinor is the mandate's spend ceiling in minor units (0 = no spending).
	// Forwarded so an autonomous agent knows its money bound up front instead of
	// discovering it post-hoc; the gateway still enforces the cap on every spend the
	// loop can see, so this narrows behavior rather than granting anything.
	MaxSpendMinor int64 `json:"max_spend_minor,omitempty"`

	// Delegation is the signed, attenuable authority a provider verifies before
	// handing work to an autonomous sub-agent. Empty is accepted only by legacy
	// in-process channels; hosted Shadway always supplies it.
	Delegation DelegationChain `json:"delegation,omitempty"`
}

// Execution is one fully-authorized action delivered to a [Channel]: the action
// itself plus everything the channel needs to carry it out safely. It exists (rather
// than a positional parameter list) so the channel port can grow new fields without
// breaking every vendor adapter, and so call sites read as named, documented fields.
//
// It is distinct from the proxy's request type on purpose: the proxy's request is
// PRE-interlock (it carries the gateway's Decision and an unresolved credential
// reference), while an Execution is POST-interlock — by the time a channel sees one,
// the Allow check has passed and the credential is resolved. A channel never sees a
// decision it could second-guess.
type Execution struct {
	// Action is the effect to execute. Its authorization already happened; the
	// channel's job is faithful execution, not policy.
	Action Action

	// Credentials is the resolved secret material for this one call. The channel
	// uses it and drops it: never logged, never persisted, never in the Result.
	Credentials Credentials

	// EphemeralInputs are one-shot human values, such as an OTP, resolved only
	// after authorization and vocabulary checks. They are never model context,
	// durable workflow state, ledger data, or result data. A channel may read them
	// only during this call and must not retain or log them.
	EphemeralInputs map[string]string

	// Protected holds protected values the broker materialized for this one call,
	// keyed by the alias the model used in [Action.Params]. It is the sibling of
	// EphemeralInputs for the protected-data plane: a channel reads a
	// [protecteddata.Plaintext] only during this call and drops it. The map is
	// json:"-" and Plaintext refuses to marshal, so an Execution can never carry a
	// protected value into any durable or model-visible surface — the alias in
	// Params is the only trace that survives. A channel reads it through
	// [Execution.ProtectedField], never directly.
	Protected map[string]protecteddata.Plaintext `json:"-"`

	// IdempotencyKey is a stable, deterministic token identifying this one logical
	// action attempt. The durable loop derives it from the task's own coordinates and
	// produces the SAME key every time it re-drives this action, including after a
	// crash-recovery replay. DBOS makes a completed step exactly-once, but it cannot
	// close the window between an external effect landing and its step result being
	// checkpointed: a crash there replays the step and re-invokes the channel. A
	// channel that performs a NON-idempotent external mutation (cancel a
	// subscription, submit an OTP, place a charge) MUST forward this key to its
	// vendor as an idempotency key — or otherwise dedupe on it — so the replay
	// returns the original outcome instead of performing the effect twice. A channel
	// whose effect is naturally idempotent (a read, a status poll) may ignore it. It
	// is never a secret and never a substitute for Credentials.
	IdempotencyKey string

	// Authority carries the governing mandate's constraints (see [Authority]). A
	// channel that delegates to an autonomous agent MUST forward its Prohibitions
	// into that agent's guardrails, so the user's "never" list binds the work all
	// the way down.
	Authority Authority

	// ParentOperationID and OriginInvocationID are backend-owned origin context for
	// an action a live operation invoked mid-flight. ParentOperationID is the
	// operation that spawned this work; OriginInvocationID is the invocation that
	// caused it. A channel that places a durable operation ([ExecutionOperation])
	// stamps them on the child it creates so the child's terminal wake routes back
	// to the parent operation, and the exact invocation, rather than to the
	// top-level task. They are set only by the runtime for a child placement and are
	// empty for every ordinary action. Like the other origin-context fields they are
	// never authored by the model and never serialized.
	ParentOperationID  string `json:"-"`
	OriginInvocationID string `json:"-"`
}

// ProtectedField returns the bytes a channel must place at the sink for a param
// whose value is a protected alias this execution disclosed, and true; for an
// ordinary param it returns nil and false, and the channel uses the literal value.
//
// It is the one supported way a channel reads a protected value. The value is a
// structural substitution: the whole param value is the alias, and the whole
// field at the sink becomes these bytes. A channel takes the bytes straight to its
// transport and never turns them into a string, logs them, or retains them past
// the call — the plaintext-hygiene discipline the protected plane depends on. A
// channel that never handles protected params need not call it.
func (e Execution) ProtectedField(paramKey string) ([]byte, bool) {
	if len(e.Protected) == 0 {
		return nil, false
	}
	alias, ok := e.Action.Params[paramKey].(string)
	if !ok {
		return nil, false
	}
	value, ok := e.Protected[alias]
	if !ok {
		return nil, false
	}
	return value.Bytes(), true
}

// ProtectedAlias returns the bytes disclosed for one alias of a param that
// carries a list of them, and true; it returns nil and false for an alias this
// execution did not disclose. It is the list-shaped sibling of
// [Execution.ProtectedField] and carries the same discipline: the bytes go
// straight to the transport, never through a string, a log, or a retained copy.
//
// A caller iterates [Action.ProtectedDisclosures] to learn which aliases the
// action disclosed. An alias in the param that is absent here was blocked or is
// awaiting a decision, and the channel proceeds without it.
func (e Execution) ProtectedAlias(alias string) ([]byte, bool) {
	value, ok := e.Protected[alias]
	if !ok {
		return nil, false
	}
	return value.Bytes(), true
}

// Channel executes one already-authorized [Action] against the outside world
// (a browser agent, a phone call, an SMS). It is the ONLY component that holds
// [Credentials], and it receives them only for an action the gateway allowed —
// proxy mode. Channels are registered by the app; the SDK routes to them but
// knows nothing about any specific one. See [Execution] for the delivery contract.
type Channel interface {
	Execute(ctx context.Context, ex Execution) (Result, error)
}
