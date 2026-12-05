// Package modeldriver is the vendor-neutral seam between shadwayd's planner and a
// reasoning model. It is EXPORTED (not internal) because model drivers live in
// their own nested modules — the core service must never import a vendor SDK, so
// each vendor's transport is isolated behind this interface and selected at the
// composition root.
//
// A [Driver] is a dumb transport and nothing more: it renders a [Request] to a
// vendor's API and returns the model's raw [Completion] — its tool calls and any
// prose — with no interpretation. Every judgment of meaning stays out of the
// driver: which tool call is a capability action versus a control directive, how
// an action's arguments map to a gateway proposal, when the run is done — all of
// that is shadwayd's planner. That split is what makes a model swap a driver swap
// and nothing else, and what lets the same durable loop run under any vendor.
package modeldriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Role is who authored a [Message]. Tool results are folded into user-role turns
// by the planner before they reach a driver, so a driver handles only the two
// conversational roles — it never needs a vendor's tool-result block shape.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// PartType is the kind of one [ContentPart].
type PartType string

const (
	PartText  PartType = "text"
	PartImage PartType = "image"
)

// ContentPart is one block of a multimodal [Message]. A text part carries Text;
// an image part carries MediaType and the raw bytes in Data — the driver owns
// the wire encoding (base64 or otherwise), so callers never pre-encode.
type ContentPart struct {
	Type PartType
	// Text is the block body when Type is PartText.
	Text string
	// MediaType is the image MIME type ("image/png") when Type is PartImage.
	MediaType string
	// Data is the raw image bytes when Type is PartImage. Leave it nil when
	// Sanitized is set.
	Data []byte
	// Sanitized carries a masked screenshot instead of Data. Only
	// protecteddata.Sanitize can construct one, so its presence proves the
	// image's protected regions were painted over — the proof the firewall
	// demands once a browser run is in its durable sensitive state.
	Sanitized *protecteddata.SanitizedImage
}

// ImageBytes returns the image payload of a PartImage part: the sanitized
// bytes when the part carries a [protecteddata.SanitizedImage], the raw bytes
// otherwise. Drivers encode this, never Data directly, so a sanitized part is
// impossible to send unmasked by accident.
func (p ContentPart) ImageBytes() []byte {
	if p.Sanitized != nil {
		return p.Sanitized.PNG()
	}
	return p.Data
}

// Message is one turn of the conversation handed to the model. Most callers
// render their turn to text in Content; a multimodal caller (the browser
// reasoner sending screenshots) sets Parts instead, and a non-nil Parts takes
// precedence over Content so the two forms can never conflict.
type Message struct {
	Role    Role
	Content string
	Parts   []ContentPart
	// Cache marks the end of a prefix that stays identical across a task's
	// calls. A driver whose vendor takes explicit cache breakpoints places one
	// here; drivers with automatic prefix caching ignore it.
	Cache bool
}

// Tool is one action the model may propose, offered to the vendor as a tool/
// function definition. The planner builds the set from the mandate's pinned
// capability revisions (and its own control tools); the driver only transports it.
type Tool struct {
	// Name is the tool identifier the model calls, and the name that comes back on
	// a [ToolCall] ("email.send", or a control tool like "finish").
	Name string
	// Description is one sentence for the model.
	Description string
	// InputSchema is the tool's input contract as a JSON Schema (2020-12) object.
	// It is passed to the vendor verbatim; the driver does not parse it.
	InputSchema json.RawMessage
}

// Request is one planning call: the system prompt, the conversation so far, the
// tools on offer, and the generation bounds.
type Request struct {
	// OnText receives ordinary assistant text deltas, never reasoning or tool JSON.
	// Returning an error cancels streaming. Nonstreaming drivers may ignore it.
	OnText func(delta string) error `json:"-"`
	// OnToolArguments receives cumulative, unvalidated tool arguments during
	// generation. Streaming-capable drivers call it synchronously; returning an
	// error cancels the request. Never execute a partial proposal. Other drivers
	// may ignore it and return the normal complete response.
	OnToolArguments func(index int, arguments string) error `json:"-"`
	// ReasoningEffort optionally requests a provider-supported reasoning budget.
	// Empty preserves the provider default; "none" requests no hidden reasoning.
	ReasoningEffort string
	// Model is the vendor's own model identifier — the part after the "vendor/"
	// prefix the [Registry] stripped ("claude-sonnet-4-5"), never the qualified
	// form. The driver already knows its vendor.
	Model string
	// System is the system prompt.
	System string
	// CacheSystem marks the end of the system prompt as the end of a prefix
	// that stays identical across a task's calls, for a caller whose tools and
	// system are stable while every message changes. Same driver contract as
	// [Message.Cache].
	CacheSystem bool
	// Messages is the conversation, oldest first. A driver requires at least one.
	Messages []Message
	// Tools are the actions the model may propose. May be empty (a pure-text turn).
	Tools []Tool
	// MaxTokens caps the response length. A driver applies a sane default when zero.
	MaxTokens int
	// SessionID is a stable identity for the run this request belongs to (the
	// task id), so a routing vendor can keep successive wakes on the same
	// endpoint and prompt cache. Optional; a driver whose vendor has no notion of
	// session affinity ignores it.
	SessionID string
	// Temperature overrides the vendor's sampling default when non-nil.
	Temperature *float64
	// FallbackModels are BARE vendor model ids — the same namespace as Model,
	// never the qualified "vendor/model" form — that THIS driver's vendor may
	// substitute when the primary model is unavailable (rate limit, outage,
	// context failure). This is transport reliability, not model selection:
	// which model should reason is decided above the registry, and a fallback
	// must never quietly mean "the task looked hard". Cross-driver failover is
	// therefore impossible here by construction and belongs to the selector.
	FallbackModels []string
	// SensitiveVision declares that this request's originating browser run is in
	// its durable sensitive state: a protected value was materialized into the
	// page, so a raw screenshot can no longer prove it shows nothing secret.
	// The caller that owns the run sets it; the protected-data firewall then
	// refuses any PartImage part that does not carry a Sanitized proof.
	SensitiveVision bool
	// RequireTool asks the vendor to constrain the completion to a tool call
	// (OpenAI dialect tool_choice "required"; Anthropic tool_choice "any").
	// Set it for a protocol that cannot accept a prose turn — the browser
	// reasoner — so the one-call rule is an API contract, not only a prompt
	// convention. Ignored when Tools is empty. A vendor may still ignore the
	// constraint (DashScope accepts and disregards it), so the caller's own
	// completion check remains the enforcement of record.
	RequireTool bool
}

// ToolCall is one tool invocation the model proposed.
type ToolCall struct {
	// ID is the vendor's identifier for this call, needed to correlate a later
	// tool result back to it.
	ID string
	// Name is the invoked tool's [Tool.Name].
	Name string
	// Input is the model-supplied arguments as raw JSON, validated against the
	// tool's schema by the planner (fail-closed), never here.
	Input json.RawMessage
}

// StopReason is the vendor-neutral reason generation stopped. The planner uses it
// to distinguish a deliberate turn end from a truncated response it must not act
// on as if complete.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"   // the model finished its turn
	StopToolUse   StopReason = "tool_use"   // the model stopped to invoke tools
	StopMaxTokens StopReason = "max_tokens" // generation hit the length cap (response may be truncated)
	StopOther     StopReason = "other"      // any other vendor-specific stop
)

// Usage is what the vendor reported consuming for one completion. Every field
// answers "what did the vendor say" — a nil pointer means the vendor did not
// report that quantity, which is a different fact from reporting zero. Money is
// an integer count of nano-dollars (1e-9 USD): usage feeds a hash-chained ledger
// and, eventually, billing, and floating-point money would make both lie.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	// UncachedInputTokens is the input quantity billed at the ordinary input
	// rate, reported explicitly or derived from the dialect's accounting (the
	// OpenAI dialect derives it from the prompt total). Nil means the vendor's
	// accounting did not determine it, not that uncached usage is zero.
	// InputTokens retains its legacy provider-native meaning for compatibility.
	UncachedInputTokens *int64
	// CacheWriteTokens is the total cache creation quantity. The lifetime
	// categories are subsets of this total and must not be charged twice.
	CacheWriteTokens   *int64
	CacheWrite5mTokens *int64
	CacheWrite1hTokens *int64
	// CachedTokens is the vendor's cache-read input quantity. Anthropic reports
	// this separately from InputTokens; OpenAI-compatible APIs include it.
	CachedTokens *int64
	// ReasoningTokens is the vendor's count of hidden reasoning output, when the
	// model reasons before answering and the vendor exposes the count.
	ReasoningTokens *int64
	// CostNanoUSD is the vendor's own charge for the call, when the vendor
	// reports one (a router does; a first-party API usually does not).
	CostNanoUSD *int64
}

// Completion is the model's raw output for one [Request]: any prose, the proposed
// tool calls in order, why generation stopped, and what the vendor reports about
// the call itself — which model actually served it (a router may substitute),
// through which provider, under what request id, at what usage.
type Completion struct {
	// CredentialOwner is set by credential routing, never by a provider response.
	CredentialOwner string
	Text            string
	ToolCalls       []ToolCall
	StopReason      StopReason
	// Reasoning is the model's hidden reasoning when the vendor returns it (a
	// thinking model's thought blocks or reasoning_content). It is carried for
	// the audit record only: it is never fed back to a model and never treated
	// as a proposal. Empty for models that do not expose it.
	Reasoning string

	// Model is the vendor's identifier of the model that actually produced this
	// completion. For a router it may differ from [Request.Model] (an "auto"
	// alias resolved, a fallback taken); an audit trail must record the truth,
	// not the request. Empty when the vendor does not echo it.
	Model string
	// Provider is the upstream inference provider a router selected. Empty for a
	// first-party API, which is its own provider.
	Provider string
	// RequestID is the vendor's identifier for this call, for support and
	// reconciliation against the vendor's own records.
	RequestID string
	// Usage is the vendor's accounting for the call, nil when none was reported.
	Usage *Usage
}

// ErrorClass is the vendor-neutral reason a model call failed. A driver knows
// its vendor's status codes and error vocabulary; the loop does not, and must
// not learn them — it decides what to do next from the class alone: retry a
// transient failure, back off a rate limit, and stop for a human on anything
// that a retry cannot fix (no credits, a bad key, a request the model rejects).
type ErrorClass string

const (
	// ClassTransient is a failure that a retry may well clear: a network reset,
	// a timeout, a vendor 5xx, an overloaded upstream.
	ClassTransient ErrorClass = "transient"
	// ClassRateLimited is the vendor refusing for now; RetryAfter says when.
	ClassRateLimited ErrorClass = "rate_limited"
	// ClassBilling is the account out of credit or over its spending cap.
	// Retrying cannot fix it; a person with a credit card can.
	ClassBilling ErrorClass = "billing"
	// ClassAuth is a missing, invalid, or revoked API key.
	ClassAuth ErrorClass = "auth"
	// ClassPermission is a valid key refused for this model or by a guardrail.
	ClassPermission ErrorClass = "permission"
	// ClassInvalidRequest is the vendor rejecting the request's shape or
	// content — the prompt too long for the model, a malformed tool schema, a
	// content-policy block. The request must change; repeating it will not.
	ClassInvalidRequest ErrorClass = "invalid_request"
	// ClassModelUnavailable is a model the vendor does not serve (or no longer
	// serves) under the requested id or routing constraints.
	ClassModelUnavailable ErrorClass = "model_unavailable"
	// ClassMalformedResponse is a 2xx whose body the driver could not turn into
	// a completion: a tool call with no name or a name that was never offered,
	// no choices, an undecodable payload. The vendor answered; the model (or
	// the vendor's serialization) produced something unusable. Models are not
	// deterministic, so asking again usually yields a well-formed turn —
	// retriable, bounded like any other.
	ClassMalformedResponse ErrorClass = "malformed_response"
	// ClassUnknown is a failure the driver could not classify. Treated as
	// non-retriable: guessing "transient" would loop on a permanent fault.
	ClassUnknown ErrorClass = "unknown"
)

// Retriable reports whether the class is one a caller should retry without
// changing anything.
func (c ErrorClass) Retriable() bool {
	return c == ClassTransient || c == ClassRateLimited || c == ClassMalformedResponse
}

// Error is a classified model-call failure. Every driver returns one for any
// failure it can attribute to the vendor or the transport, so callers switch
// on Class and never on vendor error strings. Code and Message are the
// vendor's own, kept for the log; RetryAfter is the vendor's hint when it
// gave one.
type Error struct {
	Vendor     string
	Class      ErrorClass
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
	cause      error
}

// NewError builds a classified error. cause may be nil; when set it is
// reachable through errors.Unwrap for callers that need the transport detail.
func NewError(vendor string, class ErrorClass, status int, code, message string, cause error) *Error {
	return &Error{Vendor: vendor, Class: class, StatusCode: status, Code: code, Message: message, cause: cause}
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Vendor)
	b.WriteString(": ")
	b.WriteString(string(e.Class))
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, " (%d", e.StatusCode)
		if e.Code != "" && e.Code != fmt.Sprint(e.StatusCode) {
			b.WriteString(" " + e.Code)
		}
		b.WriteString(")")
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.cause }

// ClassOf extracts the class from a driver error, or ClassUnknown for an error
// that is not a classified [Error].
func ClassOf(err error) ErrorClass {
	var e *Error
	if errors.As(err, &e) {
		return e.Class
	}
	return ClassUnknown
}

// Driver is a single vendor's transport. Implementations live in nested modules
// (shadwayd/models/*) so no vendor SDK ever enters the service; the composition
// root registers them.
type Driver interface {
	// Plan sends one request to the model and returns its raw completion. It must
	// be safe for concurrent use — the durable loop runs many tasks at once — and
	// must honor ctx cancellation.
	Plan(ctx context.Context, req Request) (Completion, error)
}

// ErrUnsupportedModel is returned by [Registry.Resolve] for a model whose vendor
// prefix has no registered driver. The service maps it to 422 model_unsupported at
// agent creation, so an unrunnable model is refused up front, never at first wake.
var ErrUnsupportedModel = fmt.Errorf("modeldriver: unsupported model")

// Registry resolves a provider-qualified model id to the driver that serves it.
// A model id is "<vendor>/<vendor-model-id>" ("anthropic/claude-sonnet-4-5"): the
// vendor prefix selects the driver, the remainder is the vendor's own id passed
// through in [Request.Model]. The registry is populated once at startup and read
// concurrently thereafter, so it takes no lock — never register after serving
// begins.
type Registry struct {
	drivers map[string]Driver
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]Driver)}
}

// Register binds a vendor prefix to its driver. It panics on an empty vendor, a
// nil driver, or a duplicate registration: all three are composition-root wiring
// bugs that must fail at startup, never silently serve the wrong model.
func (r *Registry) Register(vendor string, d Driver) {
	if vendor == "" {
		panic("modeldriver: register with empty vendor")
	}
	if d == nil {
		panic("modeldriver: register nil driver for " + vendor)
	}
	if _, dup := r.drivers[vendor]; dup {
		panic("modeldriver: duplicate driver for vendor " + vendor)
	}
	r.drivers[vendor] = d
}

// Resolve splits a qualified model id, returning the driver for its vendor and the
// bare vendor model id to place in [Request.Model]. An id without a vendor prefix,
// or one whose vendor has no driver, yields [ErrUnsupportedModel] — the single
// answer the service turns into model_unsupported.
func (r *Registry) Resolve(model string) (Driver, string, error) {
	vendor, id, ok := strings.Cut(model, "/")
	if !ok || vendor == "" || id == "" {
		return nil, "", fmt.Errorf("%w: %q is not \"vendor/model\"", ErrUnsupportedModel, model)
	}
	d, ok := r.drivers[vendor]
	if !ok {
		return nil, "", fmt.Errorf("%w: no driver for vendor %q", ErrUnsupportedModel, vendor)
	}
	return d, id, nil
}

// Supports reports whether a qualified model id resolves to a registered driver.
// It is the cheap check the agent-create path runs before persisting an agent, so
// a model it could never run is rejected at 422 rather than discovered at runtime.
func (r *Registry) Supports(model string) bool {
	_, _, err := r.Resolve(model)
	return err == nil
}

// Feature is a model capability beyond plain text completion. Callers that need
// more than text — the browser reasoner needs screenshots in and tool calls
// out — gate on features at configuration time so an incapable model is refused
// up front, never at first screenshot.
type Feature string

const (
	// FeatureVision is image input: the model accepts [PartImage] content parts.
	FeatureVision Feature = "vision"
	// FeatureTools is tool use: the model can return [ToolCall]s for offered tools.
	FeatureTools Feature = "tools"
)

// FeatureReporter is optionally implemented by a [Driver] to declare which
// features a given bare vendor model id supports. A driver that does not
// implement it declares no features — fail closed, since resolving a vendor
// prefix says nothing about what a particular model can do.
type FeatureReporter interface {
	SupportsFeature(model string, f Feature) bool
}

// SupportsFeatures reports whether a qualified model id resolves to a driver
// that declares support for every listed feature. With no features it is
// equivalent to [Registry.Supports].
func (r *Registry) SupportsFeatures(model string, feats ...Feature) bool {
	d, id, err := r.Resolve(model)
	if err != nil {
		return false
	}
	if len(feats) == 0 {
		return true
	}
	fr, ok := d.(FeatureReporter)
	if !ok {
		return false
	}
	for _, f := range feats {
		if !fr.SupportsFeature(id, f) {
			return false
		}
	}
	return true
}
