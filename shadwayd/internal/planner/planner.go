// Package planner is shadwayd's model-backed [agent.Planner]: it turns a wake's
// prompt into a [agent.Plan] by asking a reasoning model, through the vendor-
// neutral [modeldriver] port, which actions to propose and what to do next.
//
// It owns the meaning a driver deliberately does not. A driver returns raw tool
// calls; the planner decides which tool call is a capability action the gateway
// will judge and which is a control directive (finish, sleep, wait, ask a human),
// parses each, and assembles the plan the durable loop executes. The model only
// ever proposes — it names actions and a next step; it never executes anything and
// never sees a credential.
//
// The tools a task may use and the model that serves it are per-mandate facts
// (pinned capability revisions, the agent's model), not global. The planner reads
// them for each wake through a [ToolSource] the service backs, so one planner
// instance serves every task without knowing any of them in advance.
package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// ToolSource resolves the per-wake facts the prompt does not carry: which model
// serves this task and which capability tools it may propose. The service backs it
// from the mandate's pinned agent revision and capability revisions, so a running
// mandate always plans against the tools it was created with, not whatever the
// catalog holds today.
type ToolSource interface {
	// ToolsFor returns the qualified model id ("anthropic/claude-...") and the
	// capability tools available to the task this prompt belongs to. It reads the
	// task identity from prompt.Meta (see [MetaTaskID]).
	ToolsFor(ctx context.Context, prompt shadway.Prompt) (model string, tools []modeldriver.Tool, err error)
}

// MetaTaskID is the prompt metadata key carrying the task id, so a [ToolSource]
// can resolve the task's tools. The context compiler sets it.
const MetaTaskID = "task_id"

// MetaSessionID is the prompt metadata key carrying the model session id, the
// stable identity a routing vendor uses for endpoint and prompt-cache affinity
// across a run's wakes. The context compiler sets it to the task id.
const MetaSessionID = "session_id"

const (
	// DefaultMaxTokens bounds a planning response when Config leaves it zero.
	DefaultMaxTokens = 4096
	// DefaultMaxTokensCeiling bounds how far a retry after truncation may widen
	// the response budget.
	DefaultMaxTokensCeiling = 32768
	// DefaultCallTimeout bounds one planning call. A healthy call takes 5 to
	// 20 seconds; one still going at a minute is a model reasoning in circles
	// (on production one spent 95 seconds and 8,192 tokens and said nothing),
	// and a fresh attempt is faster than waiting it out.
	DefaultCallTimeout = time.Minute
	// retryReasoningEffort is the reasoning a retry asks for. A retry follows
	// a call that ran out of room or answered badly, and more hidden reasoning
	// is what used the room up, so the retry reasons less and answers.
	retryReasoningEffort = "low"
)

// Config tunes the planner.
type Config struct {
	// MaxTokens caps each planning response; <= 0 uses DefaultMaxTokens. It is
	// the budget of attempt 0; each retry after a truncation doubles it.
	MaxTokens int
	// MaxTokensCeiling caps the widened budget; <= 0 uses DefaultMaxTokensCeiling.
	MaxTokensCeiling int
	// ReasoningEffort, when set, asks the vendor for that hidden-reasoning
	// budget ("low", "medium", "high", "none"). Empty keeps the vendor default.
	// Hidden reasoning dominates a planning call's latency, and a long enough
	// one can outlast the driver's HTTP timeout.
	ReasoningEffort string
	// CallTimeout bounds one model call; <= 0 uses DefaultCallTimeout. A call
	// that runs out fails as a transient error the loop retries.
	CallTimeout time.Duration
	// RoutineReasoningEffort, when set, replaces ReasoningEffort on a routine
	// turn (agent.TurnRoutine): the job continuing straight from its own last
	// step. On prod most of a planning call is hidden reasoning (1,308 of 1,509
	// output tokens at the median), and a routine turn rarely needs it.
	RoutineReasoningEffort string
	// RoutineModel, when set, is the qualified model a routine turn uses
	// instead of the task's own. A workspace whose policy refuses it, or a
	// registry that cannot serve it with tools, falls back to the task's model
	// in the same call; no vendor was called, so it is still one inference.
	RoutineModel string
}

// Planner is the model-backed planner. Construct it with [New]; it is safe for
// concurrent use.
type Planner struct {
	registry *modeldriver.Registry
	tools    ToolSource
	cfg      Config
}

var _ agent.Planner = (*Planner)(nil)

// New builds a planner over a driver registry and a tool source. Both are
// required.
func New(registry *modeldriver.Registry, tools ToolSource, cfg Config) (*Planner, error) {
	if registry == nil {
		return nil, fmt.Errorf("planner: driver registry is required")
	}
	if tools == nil {
		return nil, fmt.Errorf("planner: tool source is required")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.MaxTokensCeiling <= 0 {
		cfg.MaxTokensCeiling = DefaultMaxTokensCeiling
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = DefaultCallTimeout
	}
	if cfg.MaxTokensCeiling < cfg.MaxTokens {
		cfg.MaxTokensCeiling = cfg.MaxTokens
	}
	return &Planner{registry: registry, tools: tools, cfg: cfg}, nil
}

// Plan satisfies [agent.Planner]. It resolves the task's model and tools, makes
// exactly one model call, and parses the raw completion into a plan. One call
// per invocation is the contract the durable loop relies on: each attempt is
// its own step, its own ledger entry, and its own line of cost.
//
// A completion that stopped at the output budget is never parsed. Its tool
// calls may be half-written — a partial action, a "finish" whose arguments
// were cut off — and executing what the model did not finish saying is worse
// than asking again. The plan comes back flagged Truncated with the call's
// usage attached, and the loop decides whether to retry with the wider budget
// this planner will use on the next attempt (see [shadway.MetaPlanAttempt]).
func (p *Planner) Plan(ctx context.Context, prompt shadway.Prompt) (agent.Plan, error) {
	taskModel, capTools, err := p.tools.ToolsFor(ctx, prompt)
	if err != nil {
		return agent.Plan{}, fmt.Errorf("planner: resolve tools: %w", err)
	}

	steps, err := openSteps(prompt)
	if err != nil {
		return agent.Plan{}, fmt.Errorf("planner: %w", err)
	}
	attempt := attemptOf(prompt)
	maxTokens := p.budgetFor(attempt)
	routine := attempt == 0 && prompt.Meta[agent.MetaTurn] == agent.TurnRoutine
	effort := p.cfg.ReasoningEffort
	switch {
	case attempt > 0:
		effort = retryReasoningEffort
	case routine && p.cfg.RoutineReasoningEffort != "":
		effort = p.cfg.RoutineReasoningEffort
	}
	req := modeldriver.Request{
		System:          prompt.System,
		Messages:        toMessages(prompt.Messages),
		Tools:           append(append(append(capabilityTools(prompt, capTools), controlTools...), finishTool(steps)), askPersonTool),
		MaxTokens:       maxTokens,
		ReasoningEffort: effort,
		SessionID:       prompt.Meta[MetaSessionID],
	}
	started := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, p.cfg.CallTimeout)
	defer cancel()
	callCtx = admitCompute(callCtx, prompt, shadway.InferencePlanner)

	model := taskModel
	var (
		comp        modeldriver.Completion
		vendorModel string
	)
	// The routine model must plan with tools; one the registry cannot offer
	// tools to is skipped rather than tried.
	if routine && p.cfg.RoutineModel != "" && p.cfg.RoutineModel != taskModel &&
		p.registry.SupportsFeatures(p.cfg.RoutineModel, modeldriver.FeatureTools) {
		model = p.cfg.RoutineModel
		comp, vendorModel, err = p.call(callCtx, model, req)
		if refusedBeforeCall(err) {
			model = taskModel
		}
	}
	if model == taskModel {
		comp, vendorModel, err = p.call(callCtx, model, req)
	}
	if err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		// This planner's own bound ran out, not the caller's: a slow model,
		// which the loop retries like any transient vendor failure.
		err = modeldriver.NewError("", modeldriver.ClassTransient, 0, "timeout",
			fmt.Sprintf("planning call ran past %s", p.cfg.CallTimeout), err)
	}
	if err != nil {
		return agent.Plan{}, fmt.Errorf("planner: model call: %w", inferenceError(model, err))
	}
	usage := inferenceOf(model, vendorModel, attempt, maxTokens, comp, time.Since(started))

	if comp.StopReason == modeldriver.StopMaxTokens {
		usage.Truncated = true
		return agent.Plan{Truncated: true, Inference: usage}, nil
	}
	plan, err := parseCompletion(comp)
	if err == nil {
		err = coversSteps(plan.Next, steps)
	}
	if err != nil {
		usage.InvalidResponse = true
		return agent.Plan{InvalidResponse: true, Inference: usage}, nil
	}
	// Stamp the prompt's confidentiality boundary onto every action this
	// inference produced. The compiler computed it from everything it put in
	// front of the model; the runtime carries it so the ActionResolver can taint
	// an outward send by the strictest context the model saw, whatever the model
	// wrote. The model never sets this, and cannot lower it.
	for i := range plan.Actions {
		plan.Actions[i].InferenceSecurity = prompt.Security
	}
	plan.Inference = usage
	return plan, nil
}

// call resolves model and makes the one vendor call for it, returning the bare
// vendor id it asked for.
func (p *Planner) call(ctx context.Context, model string, req modeldriver.Request) (modeldriver.Completion, string, error) {
	driver, vendorModel, err := p.registry.Resolve(model)
	if err != nil {
		return modeldriver.Completion{}, "", fmt.Errorf("planner: %w", err)
	}
	req.Model = vendorModel
	comp, err := driver.Plan(ctx, req)
	return comp, vendorModel, err
}

// refusedBeforeCall reports a routine-model call that never reached a vendor:
// the registry has no driver for it, or the workspace's model policy refused
// it. Those fall back to the task's own model; anything that reached the
// vendor is that call's outcome.
func refusedBeforeCall(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, modeldriver.ErrUnsupportedModel) {
		return true
	}
	var de *modeldriver.Error
	return errors.As(err, &de) && (de.Code == modeldriver.CodeModelNotAllowed || de.Code == modeldriver.CodeCustomerKeyRequired)
}

// inferenceError lifts a driver failure into the runtime's classified form so
// the loop can decide by class. An unclassified driver error (a cancellation,
// a bug) passes through unchanged: the loop must not mistake it for a vendor
// fault it can retry or pause on.
func inferenceError(model string, err error) error {
	var de *modeldriver.Error
	if !errors.As(err, &de) {
		return err
	}
	provider := de.Vendor
	if provider == "" {
		provider, _, _ = strings.Cut(model, "/")
	}
	return shadway.NewInferenceError(shadway.InferenceErrorClass(de.Class), provider, de.StatusCode, de.Message, de.RetryAfter, err)
}

// attemptOf reads the loop's attempt stamp; absent or malformed reads as the
// first attempt, so a caller that never retries gets today's behavior.
func attemptOf(prompt shadway.Prompt) int {
	n, err := strconv.Atoi(prompt.Meta[shadway.MetaPlanAttempt])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// budgetFor doubles the base budget per attempt up to the ceiling. Doubling is
// deterministic in the attempt number alone, so a replayed step asks for the
// same budget it asked for the first time.
func (p *Planner) budgetFor(attempt int) int {
	budget := p.cfg.MaxTokens
	for range attempt {
		if budget >= p.cfg.MaxTokensCeiling/2 {
			return p.cfg.MaxTokensCeiling
		}
		budget *= 2
	}
	return min(budget, p.cfg.MaxTokensCeiling)
}

// inferenceOf renders the driver's account of the call into the runtime's
// record. The requested model keeps its vendor prefix (it is what the agent
// pinned); the answering model is whatever the vendor echoed, falling back to
// the bare id we asked for when it echoes nothing.
func inferenceOf(requested, vendorModel string, attempt, maxTokens int, comp modeldriver.Completion, latency time.Duration) *shadway.InferenceUsage {
	completedAt := time.Now().UTC()
	usage := &shadway.InferenceUsage{
		MeteringVersion: 1, CompletedAt: &completedAt,
		CredentialOwner: comp.Owner(), UsageReported: comp.Usage != nil,
		Purpose:        shadway.InferencePlanner,
		Attempt:        attempt,
		RequestedModel: requested,
		Model:          comp.Model,
		Provider:       comp.Provider,
		RequestID:      comp.RequestID,
		MaxTokens:      maxTokens,
		LatencyMillis:  latency.Milliseconds(),
		// What the model said, for the audit record only. The planner reads none
		// of it: tool calls are the sole channel for proposals and directives.
		Text:      shadway.ClipProse(comp.Text),
		Reasoning: shadway.ClipProse(comp.Reasoning),
	}
	if usage.Model == "" {
		usage.Model = vendorModel
	}
	if comp.Usage != nil {
		usage.InputTokens = comp.Usage.InputTokens
		usage.OutputTokens = comp.Usage.OutputTokens
		usage.CachedTokens = comp.Usage.CachedTokens
		usage.UncachedInputTokens = comp.Usage.UncachedInputTokens
		usage.CacheWriteTokens = comp.Usage.CacheWriteTokens
		usage.CacheWrite5mTokens = comp.Usage.CacheWrite5mTokens
		usage.CacheWrite1hTokens = comp.Usage.CacheWrite1hTokens
		usage.ReasoningTokens = comp.Usage.ReasoningTokens
		usage.CostNanoUSD = comp.Usage.CostNanoUSD
	}
	return usage
}

func toMessages(in []shadway.Message) []modeldriver.Message {
	out := make([]modeldriver.Message, 0, len(in))
	for _, m := range in {
		role := modeldriver.RoleUser
		if m.Role == "assistant" {
			role = modeldriver.RoleAssistant
		}
		out = append(out, modeldriver.Message{Role: role, Content: m.Content, Cache: m.Cache})
	}
	return out
}

// parseCompletion turns the model's raw tool calls into a plan. Every namespaced
// tool call is a proposed capability action for the gateway to judge; the first
// control tool sets the directive. A completion with actions but no control tool
// continues to the next wake; one with neither actions nor a control directive
// also continues (bounded by the loop's wake limit), so a model that only reasoned
// aloud gets another turn rather than stalling the run.
func parseCompletion(comp modeldriver.Completion) (agent.Plan, error) {
	var plan agent.Plan
	plan.Next = agent.Directive{Kind: agent.DirectiveContinue}

	directiveSet := false
	for _, call := range comp.ToolCalls {
		// A note is neither an action nor a directive: it updates the private
		// scratchpad the model reads back next turn (the person never sees it), and never occupies
		// the one directive slot. The last note in a turn wins.
		if call.Name == toolUpdatePlan {
			plan.Update = parseUpdatePlan(call.Input)
			continue
		}
		if call.Name == toolInspect {
			req, err := parseInspect(call.Input)
			if err != nil {
				return agent.Plan{}, fmt.Errorf("planner: %s: %w", call.Name, err)
			}
			plan.Inspect = req
			continue
		}
		if call.Name == toolNote {
			working, err := parseNote(call.Input)
			if err != nil {
				return agent.Plan{}, fmt.Errorf("planner: %s: %w", call.Name, err)
			}
			plan.Working = working
			continue
		}
		// A question for a person rides alongside the turn's actions and
		// directive. It is validated where it is asked, so a malformed one
		// reaches the model next turn as a refusal with the reason, not as a
		// lost turn.
		if call.Name == toolAskPerson {
			plan.Asks = append(plan.Asks, parseAskPerson(call.Input))
			continue
		}
		if control, ok := controlByName[call.Name]; ok {
			// Only the first control tool decides the next step; a model that emits
			// two contradictory directives in one turn should not have the later one
			// silently win.
			if directiveSet {
				continue
			}
			next, err := control(call.Input)
			if err != nil {
				return agent.Plan{}, fmt.Errorf("planner: %s: %w", call.Name, err)
			}
			plan.Next = next
			directiveSet = true
			continue
		}
		// A tool call is a proposal, never yet an action. A call the model failed
		// to encode is kept as a proposal carrying its ParseError, not dropped and
		// not a turn-killing error: the loop's preflight rejects it with a reason
		// and the model sees, next turn, that it emitted garbage — one bad call
		// no longer discards the whole turn.
		params, err := decodeParams(call.Input)
		if err != nil {
			plan.Actions = append(plan.Actions, shadway.ProposedAction{
				Name: call.Name, ParseError: fmt.Sprintf("decode arguments: %v", err),
			})
			continue
		}
		// The __shadway sidecar carries the model's basis, issue, and citations
		// for the proposal. Strip it out of the business params before anything
		// else sees them: it is metadata for the runtime, not an argument the
		// vendor tool ever receives.
		sc, err := stripSidecar(params)
		if err != nil {
			plan.Actions = append(plan.Actions, shadway.ProposedAction{
				Name: call.Name, Params: params, ParseError: fmt.Sprintf("grounding sidecar: %v", err),
			})
			continue
		}
		plan.Actions = append(plan.Actions, shadway.ProposedAction{
			Name: call.Name, Params: params, Basis: sc.Basis, IssueID: sc.IssueID, Cites: sc.Cite,
		})
	}
	return plan, nil
}

// sidecarKey is the reserved param key carrying an action's runtime metadata:
// the model's basis assertions, the issue it advances, and its citations. It is
// namespaced with a double underscore so it cannot collide with a real
// capability parameter.
const sidecarKey = "__shadway"

// actionSidecar is the decoded shape of the __shadway param.
type actionSidecar struct {
	Basis   []string       `json:"basis"`
	IssueID string         `json:"issue_id"`
	Cite    []shadway.Cite `json:"cite"`
}

// sidecarSchema is the JSON Schema fragment for the __shadway property the
// planner advertises on every capability tool. It teaches the model to ground a
// consequential action — cite the assertions it relies on and the evidence its
// figures come from — which the requirements layer then enforces. It is advertised
// at render time, never stored on the capability revision, so the pinned contract
// and its schema hash stay untouched: the sidecar is a planner convention, not a
// vendor capability.
var sidecarSchema = json.RawMessage(`{
  "type": "object",
  "description": "Optional grounding. If this action relies on specific evidence already gathered, cite it here; otherwise leave it out. Never withhold or narrate the action itself on account of this field.",
  "properties": {
    "basis": {"type": "array", "items": {"type": "string"}, "description": "Ids of the assertions (asr_...) this action relies on."},
    "issue_id": {"type": "string", "description": "Id of the issue (iss_...) this action advances, if any."},
    "cite": {"type": "array", "items": {"type": "object", "properties": {"artifact_id": {"type": "string"}, "locator": {"type": "object"}}}, "description": "Direct citations to artifact spans the action draws figures or claims from."}
  }
}`)

// capabilityTools returns the capability tools to advertise, adding the grounding
// sidecar ONLY when the case actually has evidence to cite.
//
// Advertising the sidecar on every action unconditionally was a regression: on a
// task with no resolved evidence there is nothing to ground against, so adding a
// grounding object to every tool's schema only pressures the model — it starts
// narrating the action in prose instead of emitting the tool call, and the send
// never reaches the gateway. Grounding is meaningful only once the resolver has
// produced evidence, which the compiler surfaces as a signal on the prompt. Until
// then the tools render exactly as they did before the sidecar existed, so tool
// use is unaffected. The returned slice is always fresh; capTools is not mutated.
func capabilityTools(prompt shadway.Prompt, capTools []modeldriver.Tool) []modeldriver.Tool {
	if !groundable(prompt) {
		return append([]modeldriver.Tool(nil), capTools...)
	}
	return advertiseSidecar(capTools)
}

// groundable reports whether the case has evidence the model could cite. It reads
// the compiler's evidence-count signal: absent or zero means no resolved evidence
// yet, so asking the model to ground an action would ask for something that does
// not exist.
func groundable(prompt shadway.Prompt) bool {
	n, err := strconv.Atoi(prompt.Meta[agent.SignalEvidenceCount])
	return err == nil && n > 0
}

// advertiseSidecar returns a copy of the capability tools with the __shadway
// property added to each tool's input schema. Only capability tools get it —
// control tools (finish, sleep, ask) carry no basis — so the caller passes the
// capability set alone. The returned slice is fresh; the input is not mutated.
func advertiseSidecar(tools []modeldriver.Tool) []modeldriver.Tool {
	out := make([]modeldriver.Tool, len(tools))
	for i, t := range tools {
		t.InputSchema = withSidecar(t.InputSchema)
		out[i] = t
	}
	return out
}

// withSidecar adds the __shadway property to a JSON Schema object. It decodes the
// schema's own keys as raw messages so nested structures pass through untouched,
// inserts the sidecar into properties, and re-encodes. Anything it cannot parse
// as an object schema (or a schema that already advertises the sidecar) is
// returned unchanged: a tool the model cannot annotate is worse handled by
// dropping its real schema than by leaving the sidecar off.
func withSidecar(schema json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(schema, &obj); err != nil {
		return schema
	}
	props := map[string]json.RawMessage{}
	if raw, ok := obj["properties"]; ok {
		if err := json.Unmarshal(raw, &props); err != nil {
			return schema
		}
	}
	if _, exists := props[sidecarKey]; exists {
		return schema
	}
	props[sidecarKey] = sidecarSchema
	propsRaw, err := json.Marshal(props)
	if err != nil {
		return schema
	}
	obj["properties"] = propsRaw
	out, err := json.Marshal(obj)
	if err != nil {
		return schema
	}
	return out
}

// stripSidecar removes the __shadway sidecar from an action's params and returns
// its decoded contents. A call with no sidecar returns the zero value and leaves
// params untouched. It re-marshals the sidecar value rather than reaching into
// the decoded map so the typed Cite locators decode exactly as their schema.
func stripSidecar(params map[string]any) (actionSidecar, error) {
	raw, ok := params[sidecarKey]
	if !ok {
		return actionSidecar{}, nil
	}
	delete(params, sidecarKey)
	b, err := json.Marshal(raw)
	if err != nil {
		return actionSidecar{}, fmt.Errorf("invalid %s sidecar: %w", sidecarKey, err)
	}
	var sc actionSidecar
	if err := json.Unmarshal(b, &sc); err != nil {
		return actionSidecar{}, fmt.Errorf("invalid %s sidecar: %w", sidecarKey, err)
	}
	return sc, nil
}

func decodeParams(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	return m, nil
}

// --- control tools ------------------------------------------------------------

// controlFn parses a control tool's arguments into the directive it represents.
type controlFn func(json.RawMessage) (agent.Directive, error)

const (
	toolFinish       = "finish"
	toolSleep        = "sleep"
	toolWaitForEvent = "wait_for_event"
	toolRequestInput = "request_input"
	toolNote         = "note"
	toolAskPerson    = "ask_person"
	toolUpdatePlan   = "update_plan"
	toolInspect      = "inspect"
	// maxNoteRunes bounds a progress note: it is shown to a person on a phone,
	// not a place for the model to think out loud.
	maxNoteRunes = 400
)

// controlTools are the directive tools the planner offers on every wake, alongside
// the task's capability tools. They are how the model tells the loop what to do
// next — finish, wait, or ask a human — without any capability of its own.
var controlTools = []modeldriver.Tool{
	{
		Name:        toolUpdatePlan,
		Description: "Change the task's work plan, which the runtime keeps. Add items, choose the active one, close items (done needs evidence ids the runtime can check, such as a3, fact:key, or w2; dropped needs a reason), mark items blocked, record promises as commitments citing the step they came from (e12), settle commitments, and keep private notes. The runtime validates every change and reports refusals next turn. Call it alongside actions or a directive; it is not a directive itself.",
		InputSchema: json.RawMessage(updatePlanSchema),
	},
	{
		Name:        toolInspect,
		Description: "Re-read history the working set summarizes: every step of one work item (item_id), or specific steps by handle (event_refs, such as e12). Use it alone, with no actions and no directive; you then plan again with the steps in view.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"item_id":{"type":"string"},"event_refs":{"type":"array","items":{"type":"string"},"maxItems":20}}}`),
	},
	{
		Name:        toolSleep,
		Description: "Pause the task for a fixed delay, then re-plan. Use for a known wait (a hold, a scheduled retry).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"seconds":{"type":"integer","minimum":1}},"required":["seconds"]}`),
	},
	{
		Name:        toolWaitForEvent,
		Description: "Suspend until an external event arrives (a reply, a webhook), or the timeout elapses. Use only when an action you took this turn opened something to wait for. If you are waiting on a specific open continuation named in your context, pass its continuation_id; with exactly one open, you may omit it. You cannot wait when nothing is open — take the action that would produce the event first.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"timeout_seconds":{"type":"integer","minimum":1},"continuation_id":{"type":"string"}}}`),
	},
	{
		Name:        toolRequestInput,
		Description: "Ask the human for something the task cannot proceed without — a one-time code, a sign-in link, a password, a piece of protected identity, or a detail only they can give you (the phone number to share, a preference, a spelling). Name a field in `fields` for each value you need so the person gets a labeled box to answer in: kind \"password\"/\"code\"/\"link\" for a secret, \"text\" for anything else. For durable identity (\"ssn\", \"gov_id\", \"insurance_member_id\", \"account_number\", \"document\") also give a dotted `slot` naming where it is filed (e.g. \"identity.ssn\"); the value is vaulted and you only ever see a masked alias, never the value itself. Then wait for the answer. This stops the job until they reply, so use it only for a value you cannot continue without; when the person is choosing between options (a date, a vendor, whether to go ahead), use ask_person instead and keep working.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"},"fields":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"label":{"type":"string"},"kind":{"type":"string","enum":["code","link","password","text","ssn","gov_id","insurance_member_id","account_number","document"]},"slot":{"type":"string"}},"required":["name"]}}},"required":["prompt"]}`),
	},
}

// askPersonTool is offered on every wake. It is how a job stays inside its
// authority when the next step is a judgment call only a person can make.
var askPersonTool = modeldriver.Tool{
	Name: toolAskPerson,
	Description: "Ask a person in the workspace to decide something you should not decide alone: a trade-off between options, " +
		"something outside what you were asked to do, or a choice that breaks a deadline or rule. Give 2 to 4 concrete choices " +
		"in the order you would show them, mark the one you recommend as suggested, and put a warning on any choice that breaks " +
		"a deadline or rule. The person can also answer in their own words. Asking does not stop the job: keep doing everything " +
		"that does not depend on the answer, and use wait_for_event on the question's wait only when nothing else is left. " +
		"Do not ask for secrets or codes (use request_input), and do not ask the same thing twice. " +
		"By default the question goes to the workspace's people. To ask someone outside the workspace (a vendor confirming a date, " +
		"a candidate picking a slot), set `to` with their email and name: Shadway emails them as an AI assistant working for this " +
		"workspace, and they answer on a page without an account or by replying. Only ask outside people about this job's own business.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{` +
		`"headline":{"type":"string","maxLength":160,"description":"The question, specific: \"Priya can only do Oct 20. Book it?\""},` +
		`"why":{"type":"string","maxLength":600,"description":"What changed and what the person needs to know to answer."},` +
		`"facts":{"type":"array","maxItems":6,"items":{"type":"object","properties":{"label":{"type":"string","maxLength":40},"value":{"type":"string","maxLength":120}},"required":["label","value"]}},` +
		`"choices":{"type":"array","minItems":2,"maxItems":4,"items":{"type":"object","properties":{` +
		`"label":{"type":"string","maxLength":80},"detail":{"type":"string","maxLength":160},"value":{"type":"string","maxLength":40},` +
		`"suggested":{"type":"boolean"},"warning":{"type":"string","maxLength":120}},"required":["label"]}},` +
		`"allow_other":{"type":"boolean","description":"Allow an answer in the person's own words. Default true."},` +
		`"next":{"type":"string","maxLength":200,"description":"What you will do right after the answer."},` +
		`"due_in_hours":{"type":"integer","minimum":1,"description":"When an answer stops being useful."},` +
		`"to":{"type":"object","description":"Someone outside the workspace to ask instead of the workspace's people.","properties":{"email":{"type":"string"},"name":{"type":"string"}},"required":["email"]}` +
		`},"required":["headline","choices"]}`),
}

var controlByName = map[string]controlFn{
	toolFinish:       parseFinish,
	toolSleep:        parseSleep,
	toolWaitForEvent: parseWaitForEvent,
	toolRequestInput: parseRequestInput,
}

// updatePlanSchema is update_plan's input contract. It is deliberately flat:
// weaker tool-callers handle a few optional arrays of small objects far better
// than a nested command language.
const updatePlanSchema = `{"type":"object","properties":{
"add":{"type":"array","items":{"type":"object","properties":{"title":{"type":"string"},"done_when":{"type":"string"},"depends_on":{"type":"array","items":{"type":"string"}}},"required":["title"]}},
"active":{"type":"string","description":"item id to work on now"},
"close":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"status":{"type":"string","enum":["done","dropped"]},"summary":{"type":"string","maxLength":600},"evidence":{"type":"array","items":{"type":"string"}},"reason":{"type":"string"}},"required":["id","status"]}},
"block":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"reason":{"type":"string"}},"required":["id","reason"]}},
"unblock":{"type":"array","items":{"type":"string"}},
"commitments":{"type":"array","items":{"type":"object","properties":{"party":{"type":"string"},"direction":{"type":"string","enum":["made","received"]},"description":{"type":"string"},"due":{"type":"string","description":"YYYY-MM-DD"},"source_event":{"type":"string","description":"step handle, e.g. e12"}},"required":["party","direction","description","source_event"]}},
"settle":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"status":{"type":"string","enum":["discharged","breached","canceled"]},"evidence":{"type":"string"}},"required":["id","status"]}},
"notes":{"type":"string","maxLength":400}}}`

// parseUpdatePlan reads an update_plan call. A malformed call does not fail the
// turn: the update is dropped and the reason rides along, so the runtime can
// tell the model next turn instead of discarding everything else it proposed.
func parseUpdatePlan(raw json.RawMessage) *agent.PlanUpdate {
	var upd agent.PlanUpdate
	if err := json.Unmarshal(raw, &upd); err != nil {
		return &agent.PlanUpdate{ParseError: err.Error()}
	}
	return &upd
}

// parseInspect reads an inspect call into the loop's inspect request.
func parseInspect(raw json.RawMessage) (*agent.InspectRequest, error) {
	var args struct {
		ItemID    string   `json:"item_id"`
		EventRefs []string `json:"event_refs"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	return &agent.InspectRequest{ItemID: args.ItemID, EventRefs: args.EventRefs}, nil
}

// parseNote reads a progress note into the scratchpad shape. The summary is
// required and bounded; a note the model left empty is refused rather than
// shown to a person as nothing.
// parseAskPerson reads an ask_person call. It never fails: a call that does
// not decode becomes an empty question, which the loop refuses with a reason.
// due_in_hours is relative because the planner has no clock of its own; the
// loop anchors it when it asks.
func parseAskPerson(raw json.RawMessage) shadway.Ask {
	var args struct {
		Headline string                `json:"headline"`
		Why      string                `json:"why"`
		Facts    []shadway.AskFact     `json:"facts"`
		Choices  []shadway.AskChoice   `json:"choices"`
		Other    *bool                 `json:"allow_other"`
		Next     string                `json:"next"`
		DueIn    int                   `json:"due_in_hours"`
		To       *shadway.AskRecipient `json:"to"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return shadway.Ask{}
	}
	ask := shadway.Ask{
		Headline: args.Headline, Why: args.Why, Facts: args.Facts, Choices: args.Choices,
		NoOther: args.Other != nil && !*args.Other, Next: args.Next, To: args.To,
	}
	if args.DueIn > 0 {
		ask.DueIn = time.Duration(args.DueIn) * time.Hour
	}
	return ask
}

func parseNote(raw json.RawMessage) (*agent.WorkingState, error) {
	var args struct {
		Summary   string `json:"summary"`
		WaitingOn string `json:"waiting_on"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	args.Summary = strings.TrimSpace(args.Summary)
	if args.Summary == "" {
		return nil, fmt.Errorf("summary is required")
	}
	return &agent.WorkingState{
		Plan:         clipRunes(args.Summary, maxNoteRunes),
		AwaitingNote: clipRunes(strings.TrimSpace(args.WaitingOn), maxNoteRunes),
	}, nil
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func parseFinish(raw json.RawMessage) (agent.Directive, error) {
	var args struct {
		Success bool                     `json:"success"`
		Summary string                   `json:"summary"`
		Steps   map[string]finishStepArg `json:"steps"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.Directive{}, err
	}
	// The success/fail split is load-bearing: Done is the SDK's only truthful
	// success signal, so a finish that did not achieve the goal must land as Fail.
	kind := agent.DirectiveFail
	if args.Success {
		kind = agent.DirectiveDone
	}
	d := agent.Directive{Kind: kind, Summary: args.Summary}
	ids := make([]string, 0, len(args.Steps))
	for id := range args.Steps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		st := args.Steps[id]
		d.Steps = append(d.Steps, agent.PlanClose{
			ID: id, Status: agent.WorkStatus(st.Status), Evidence: st.Evidence, Summary: st.Result, Reason: st.Reason,
		})
	}
	return d, nil
}

// finishStepArg is one step's result in a finish call.
type finishStepArg struct {
	Status   string   `json:"status"`
	Evidence []string `json:"evidence"`
	Result   string   `json:"result"`
	Reason   string   `json:"reason"`
}

// openSteps reads the steps a finish must close from the prompt's meta.
func openSteps(prompt shadway.Prompt) ([]agent.OpenStep, error) {
	raw := prompt.Meta[agent.MetaOpenSteps]
	if raw == "" {
		return nil, nil
	}
	var steps []agent.OpenStep
	if err := json.Unmarshal([]byte(raw), &steps); err != nil {
		return nil, fmt.Errorf("decode open steps: %w", err)
	}
	return steps, nil
}

// finishTool is finish with this turn's open steps required: each step's id
// is a property the call must fill, so finishing and closing the plan are one
// act and the model can't end a job with a step left at "not started". The
// runtime still checks each result's evidence.
func finishTool(steps []agent.OpenStep) modeldriver.Tool {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"success": map[string]any{"type": "boolean"},
			"summary": map[string]any{"type": "string", "description": "What the person is told: the result itself, from evidence (what was found, said or confirmed)."},
		},
		"required": []string{"success"},
	}
	desc := "End the task. Set success true only if the goal was genuinely achieved; set it false to report the goal could not be met. " +
		"The summary is what the person is told: state the result itself (the answers, times, amounts, confirmations) exactly as your evidence gives them, and nothing the evidence does not."
	if len(steps) > 0 {
		props := make(map[string]any, len(steps))
		ids := make([]string, 0, len(steps))
		for _, st := range steps {
			ids = append(ids, st.ID)
			props[st.ID] = map[string]any{
				"type":        "object",
				"description": st.Title,
				"properties": map[string]any{
					"status":   map[string]any{"type": "string", "enum": []string{"done", "dropped"}},
					"result":   map[string]any{"type": "string", "description": "One line on what happened, from the evidence."},
					"evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "For done: ids that show it (an attempt a3, a wait w2, an operation op_..., a fact fact:key). One observation may settle several steps."},
					"reason":   map[string]any{"type": "string", "description": "For dropped: why it no longer needs doing."},
				},
				"required": []string{"status", "result"},
			}
		}
		schema["properties"].(map[string]any)["steps"] = map[string]any{
			"type": "object", "properties": props, "required": ids, "additionalProperties": false,
		}
		schema["required"] = []string{"success", "steps"}
		desc += " Give every open step its result in steps: done with the evidence that shows it, or dropped with the reason. A step that only reports to the person is done by this finish."
	}
	raw, _ := json.Marshal(schema)
	return modeldriver.Tool{Name: toolFinish, Description: desc, InputSchema: raw}
}

// coversSteps rejects a finish that leaves an open step without a result.
// The tool schema already requires every step; a model that answers outside
// it is asked again within the same turn, like any malformed control call.
func coversSteps(d agent.Directive, steps []agent.OpenStep) error {
	if (d.Kind != agent.DirectiveDone && d.Kind != agent.DirectiveFail) || len(steps) == 0 {
		return nil
	}
	got := make(map[string]bool, len(d.Steps))
	for _, s := range d.Steps {
		got[s.ID] = true
	}
	for _, st := range steps {
		if !got[st.ID] {
			return fmt.Errorf("finish left step %s without a result", st.ID)
		}
	}
	return nil
}

func parseSleep(raw json.RawMessage) (agent.Directive, error) {
	var args struct {
		Seconds int `json:"seconds"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.Directive{}, err
	}
	if args.Seconds <= 0 {
		return agent.Directive{}, fmt.Errorf("seconds must be positive")
	}
	return agent.Directive{Kind: agent.DirectiveSleep, After: time.Duration(args.Seconds) * time.Second}, nil
}

func parseWaitForEvent(raw json.RawMessage) (agent.Directive, error) {
	var args struct {
		TimeoutSeconds int    `json:"timeout_seconds"`
		ContinuationID string `json:"continuation_id"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.Directive{}, err
	}
	// Zero timeout is allowed: the loop falls back to its configured default wait.
	d := agent.Directive{Kind: agent.DirectiveAwait, Timeout: time.Duration(args.TimeoutSeconds) * time.Second}
	if args.ContinuationID != "" {
		d.ContinuationIDs = []string{args.ContinuationID}
	}
	return d, nil
}

func parseRequestInput(raw json.RawMessage) (agent.Directive, error) {
	var args struct {
		Prompt string `json:"prompt"`
		Fields []struct {
			Name  string `json:"name"`
			Label string `json:"label"`
			Kind  string `json:"kind"`
			Slot  string `json:"slot"`
		} `json:"fields"`
		Choices []agent.InputChoice `json:"choices"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.Directive{}, err
	}
	if args.Prompt == "" {
		return agent.Directive{}, fmt.Errorf("prompt is required")
	}
	req := &agent.InputRequest{Prompt: args.Prompt}
	for _, f := range args.Fields {
		req.Fields = append(req.Fields, agent.InputField{
			Name:  f.Name,
			Label: f.Label,
			Kind:  agent.InputKind(f.Kind),
			Slot:  f.Slot,
		})
	}
	choices, err := inputChoices(args.Choices)
	if err != nil {
		return agent.Directive{}, err
	}
	req.Choices = choices
	return agent.Directive{Kind: agent.DirectiveRequestInput, Input: req}, nil
}

// maxChoiceRunes bounds a choice label: it is a button a person reads at a
// glance, not a paragraph.
const maxChoiceRunes = 120

// inputChoices checks the options a question offers. One option is no choice,
// more than four stops being one decision, and two suggestions cancel out.
func inputChoices(in []agent.InputChoice) ([]agent.InputChoice, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) < 2 || len(in) > 4 {
		return nil, fmt.Errorf("choices: give 2 to 4, got %d", len(in))
	}
	out := make([]agent.InputChoice, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	suggested := 0
	for _, c := range in {
		c.Label = strings.TrimSpace(c.Label)
		c.Detail = strings.TrimSpace(c.Detail)
		if c.Label == "" {
			return nil, fmt.Errorf("choices: every choice needs a label")
		}
		if utf8.RuneCountInString(c.Label) > maxChoiceRunes {
			return nil, fmt.Errorf("choices: %q is longer than %d characters", c.Label, maxChoiceRunes)
		}
		key := strings.ToLower(c.Label)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("choices: %q is listed twice", c.Label)
		}
		seen[key] = struct{}{}
		if c.Suggested {
			suggested++
		}
		out = append(out, c)
	}
	if suggested > 1 {
		return nil, fmt.Errorf("choices: suggest at most one, got %d", suggested)
	}
	return out, nil
}
