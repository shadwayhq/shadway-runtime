package shadway

import (
	"fmt"
	"time"
	"unicode/utf8"
)

// InferencePurpose names which part of the runtime a model call served. One
// mandate can pay for inference in several places — the planner, a browser
// reasoner driving a session, a voice model on a call, a verifier — and an
// account of "what did this task cost" is only true if every one of them
// meters through the same record. New purposes are added here, never as
// ad hoc strings.
type InferencePurpose string

const (
	InferencePlanner         InferencePurpose = "planner"
	InferenceBrowserReasoner InferencePurpose = "browser_reasoner"
	InferenceVoice           InferencePurpose = "voice"
	InferenceVerification    InferencePurpose = "verification"
	InferenceRouter          InferencePurpose = "router"
	// InferenceResearchPlan is the resolver's first pass: choosing which staged
	// candidates to fetch and which searches to run against the routed sources.
	InferenceResearchPlan InferencePurpose = "research_plan"
	// InferenceResearchSynthesis is the resolver's second pass: turning the
	// artifacts fetched this round into assertions, evidence, and issue updates.
	InferenceResearchSynthesis InferencePurpose = "research_synthesis"
)

// InferenceUsage is the runtime's account of one model call: who asked, which
// model was requested and which actually answered (a router may substitute),
// through which provider, and what it consumed. It is recorded in the ledger
// as its own attestation, so an audit can reconstruct every call a task made —
// including calls whose output was discarded, such as a truncated attempt.
//
// Money is integer nano-dollars (1e-9 USD). Pointer fields are "the vendor did
// not report this", distinct from zero; a nil cost on a first-party API is the
// normal case, not a missing value.
type InferenceUsage struct {
	// MeteringVersion distinguishes native accounting from historical audit-only
	// records. Version zero is never retroactively converted into customer usage.
	MeteringVersion int              `json:"metering_version,omitempty"`
	CompletedAt     *time.Time       `json:"completed_at,omitempty"`
	CredentialOwner string           `json:"credential_owner,omitempty"`
	UsageReported   bool             `json:"usage_reported,omitempty"`
	Purpose         InferencePurpose `json:"purpose"`
	// Attempt is the zero-based model-call attempt within one wake for this
	// purpose; the loop stamps it, so an audit can see how many calls a wake
	// took and why (see Truncated).
	Attempt int `json:"attempt"`

	// RequestedModel is the provider-qualified id the run asked for
	// ("openrouter/qwen/qwen3-235b-a22b-2507"); Model is the vendor's own id of
	// what answered, when it echoes one. Provider is the upstream a router
	// selected, empty for a first-party API.
	RequestedModel string `json:"requested_model"`
	Model          string `json:"model,omitempty"`
	Provider       string `json:"provider,omitempty"`
	// RequestID is the vendor's identifier for the call.
	RequestID string `json:"request_id,omitempty"`

	// Cache creation lifetimes are subsets of CacheWriteTokens. These fields
	// preserve the adapter's native accounting; absent categories stay unknown.
	UncachedInputTokens *int64 `json:"uncached_input_tokens,omitempty"`
	CacheWriteTokens    *int64 `json:"cache_write_tokens,omitempty"`
	CacheWrite5mTokens  *int64 `json:"cache_write_5m_tokens,omitempty"`
	CacheWrite1hTokens  *int64 `json:"cache_write_1h_tokens,omitempty"`

	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CachedTokens    *int64 `json:"cached_tokens,omitempty"`
	ReasoningTokens *int64 `json:"reasoning_tokens,omitempty"`
	CostNanoUSD     *int64 `json:"cost_nano_usd,omitempty"`

	// MaxTokens is the output budget the call was made with, and Truncated
	// whether generation hit it — the pair explains a retried attempt.
	MaxTokens       int  `json:"max_tokens,omitempty"`
	Truncated       bool `json:"truncated,omitempty"`
	InvalidResponse bool `json:"invalid_response,omitempty"`
	// LatencyMillis is wall time for the call as the runtime saw it.
	LatencyMillis int64 `json:"latency_millis,omitempty"`

	// Text is the prose the model produced alongside (or instead of) its tool
	// calls, and Reasoning its hidden reasoning when the vendor returns one.
	// Both are retained for audit — "why did it do that" must be answerable
	// from the record, not reconstructed — and for nothing else: they carry no
	// authority, they are never shown back to the model, never enter the
	// public event stream or a mandate's view, and are bounded at
	// [MaxInferenceProseBytes] so a verbose model cannot bloat the ledger.
	// They live only in the ledger entry, not in the run's replay state.
	Text      string `json:"text,omitempty"`
	Reasoning string `json:"reasoning,omitempty"`
}

// MaxInferenceProseBytes bounds each of InferenceUsage.Text and Reasoning.
const MaxInferenceProseBytes = 16 << 10

// ClipProse truncates s to MaxInferenceProseBytes on a rune boundary, marking
// the cut so a reader knows the record is partial.
func ClipProse(s string) string {
	if len(s) <= MaxInferenceProseBytes {
		return s
	}
	cut := MaxInferenceProseBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…[truncated]"
}

// WithoutProse returns a copy with Text and Reasoning cleared — the shape kept
// in replay state and anywhere else the prose has no business being.
func (u *InferenceUsage) WithoutProse() *InferenceUsage {
	if u == nil {
		return nil
	}
	c := *u
	c.Text, c.Reasoning = "", ""
	return &c
}

// InferenceErrorClass is why a model call failed, in terms the durable loop
// acts on. It mirrors the model driver port's classification so the loop can
// choose a response without knowing any vendor: retry what may clear, back
// off what is rate limited, and pause for a person on what only a person can
// fix — no credits, a revoked key, a request the model will never accept.
type InferenceErrorClass string

const (
	InferenceTransient        InferenceErrorClass = "transient"
	InferenceRateLimited      InferenceErrorClass = "rate_limited"
	InferenceBilling          InferenceErrorClass = "billing"
	InferenceAuth             InferenceErrorClass = "auth"
	InferencePermission       InferenceErrorClass = "permission"
	InferenceInvalidRequest   InferenceErrorClass = "invalid_request"
	InferenceModelUnavailable InferenceErrorClass = "model_unavailable"
	// InferenceMalformedResponse is a vendor answer the runtime could not use
	// (a nameless tool call, an unoffered tool, no choices). Asking again
	// usually works, so it is retriable like a transient fault.
	InferenceMalformedResponse InferenceErrorClass = "malformed_response"
	InferenceUnknown           InferenceErrorClass = "unknown"
)

// Retriable reports whether the failure may clear on its own.
func (c InferenceErrorClass) Retriable() bool {
	return c == InferenceTransient || c == InferenceRateLimited || c == InferenceMalformedResponse
}

// InferenceError is a classified model-call failure surfaced to the durable
// loop. The planner wraps every driver failure in one, so the loop's policy
// switches on Class — never on a message. Provider and Message are for the
// human who reads the paused mandate's summary or the log; they carry no
// secret and no prompt content.
type InferenceError struct {
	Class      InferenceErrorClass
	Provider   string
	StatusCode int
	Message    string
	RetryAfter time.Duration
	cause      error
}

// NewInferenceError wraps a driver failure. cause is reachable via errors.Unwrap.
func NewInferenceError(class InferenceErrorClass, provider string, status int, message string, retryAfter time.Duration, cause error) *InferenceError {
	return &InferenceError{Class: class, Provider: provider, StatusCode: status, Message: message, RetryAfter: retryAfter, cause: cause}
}

func (e *InferenceError) Error() string {
	msg := fmt.Sprintf("inference: %s from %s", e.Class, e.Provider)
	if e.StatusCode != 0 {
		msg += fmt.Sprintf(" (%d)", e.StatusCode)
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	return msg
}

func (e *InferenceError) Unwrap() error { return e.cause }

// MetaPlanAttempt is the [Prompt.Meta] key carrying the zero-based attempt
// number of the current planning call within a wake. The durable loop stamps
// it before each model call, so a planner can widen its output budget on a
// retry after truncation while the loop keeps each call its own durable
// operation.
const MetaPlanAttempt = "plan_attempt"
