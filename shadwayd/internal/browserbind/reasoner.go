package browserbind

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// decisionKind is what the reasoner chose for one turn.
type decisionKind int

const (
	decisionAct decisionKind = iota
	decisionDone
	decisionFail
	decisionRequestInput
	decisionProtectedFill
	decisionProtectedUpload
	decisionProtocol // the model violated the one-action tool protocol
	decisionPage     // one element-ref page act (see pageDecision)
)

// decision is one reasoner turn's outcome: exactly one computer action, or a
// control choice that settles the run.
type decision struct {
	kind      decisionKind
	act       browser.Act
	summary   string
	rationale string
	alias     string
	element   string
	semantic  string
	// page is set on a run driven by element refs: the act, and the model's
	// verbatim copy of its target's role and name.
	page pageDecision
	// turn is the shape of the answer the decision came from, recorded when
	// the answer cannot be acted on.
	turn turnShape
}

// turnShape is how a model answer ended and what it used. Never its text.
type turnShape struct {
	stop      modeldriver.StopReason
	calls     int
	output    *int64
	reasoning *int64
	model     string
	provider  string
}

func shapeOf(comp modeldriver.Completion) turnShape {
	t := turnShape{stop: comp.StopReason, calls: len(comp.ToolCalls), model: comp.Model, provider: comp.Provider}
	if comp.Usage != nil {
		out := comp.Usage.OutputTokens
		t.output, t.reasoning = &out, comp.Usage.ReasoningTokens
	}
	return t
}

// observation is what one loop turn saw. A non-sensitive run carries the raw
// frame; a sensitive run carries a sanitized frame plus guard-cleared DOM
// text, or nothing at all (withheld) while the page may still show a
// protected value.
type observation struct {
	// screenshot is the raw frame. Set only while the run is not sensitive.
	screenshot browser.Screenshot
	// sanitized is the masked frame, present once a sensitive run's DOM text
	// proved clean. Its type is the proof the model firewall demands.
	sanitized *protecteddata.SanitizedImage
	// pageText is the guard-cleared DOM text of a sensitive run, bounded.
	pageText string
	// withheld reports that a sensitive run's page content could not be proven
	// clean, so the model gets the URL and nothing else this turn.
	withheld bool
	// title and text are the page's own title and visible text, read from the
	// browser. Web content: shown to the model as untrusted data. Never set on
	// a sensitive run.
	title string
	text  string
}

// decideInput is what the reasoner sees for one step.
type decideInput struct {
	run        storage.BrowserRun
	authority  TaskAuthority
	obs        observation
	currentURL string
	// history is the run's recent steps with their measured outcomes, oldest
	// first. Without it the model cannot tell an action did nothing.
	history []stepRecord
	// warning is the progress governor's note for this turn, if any.
	warning string
}

// maxPromptPageText bounds the page text sent per turn.
const maxPromptPageText = 6000

// reconcileInput is a takeover reconciliation turn.
type reconcileInput struct {
	operationID string
	step        storage.BrowserRunStep
	currentURL  string
	// treeBefore and treeNow are the page's tree hashes before the step and
	// now, on a run driven by element refs.
	treeBefore string
	treeNow    string
}

// reasoner is the browser sub-agent's cognition: it compiles the run's mandate
// projection plus the latest screenshot into a model request and parses the one
// tool call back into a decision. It is a Shadway component, not the vendor's —
// the model sees a bounded projection and a tiny tool surface, never the
// mandate, the transcript, or any other capability.
type inferenceRecorder interface {
	RecordInference(context.Context, string, string, string, *shadway.InferenceUsage) error
}

type reasoner struct {
	models   *modeldriver.Registry
	recorder inferenceRecorder
}

// newReasoner builds the reasoner over the model registry.
func newReasoner(models *modeldriver.Registry) *reasoner {
	return &reasoner{models: models}
}

// Decide runs one planning turn and returns the chosen action or control
// decision. A model that is unreachable returns an error (the run fails
// model_error); a model that breaks the tool protocol returns decisionProtocol.
func (r *reasoner) Decide(ctx context.Context, in decideInput) (decision, error) {
	parts := []modeldriver.ContentPart{{Type: modeldriver.PartText, Text: observationText(in)}}
	switch {
	case !in.run.Sensitive:
		parts = append(parts, modeldriver.ContentPart{
			Type: modeldriver.PartImage, MediaType: "image/png", Data: in.obs.screenshot.PNG,
		})
	case in.obs.sanitized != nil:
		// A sensitive run's frame rides only as its sanitizer proof; the
		// firewall refuses a raw image once SensitiveVision is set.
		parts = append(parts, modeldriver.ContentPart{
			Type: modeldriver.PartImage, MediaType: "image/png", Sanitized: in.obs.sanitized,
		})
	}
	comp, err := r.complete(ctx, in.run, systemPrompt(in), parts, toolsFor(in.run.ProtectedAliases))
	if err != nil {
		return decision{}, err
	}
	dec, err := parseDecision(comp)
	dec.turn = shapeOf(comp)
	return dec, err
}

// complete runs one metered model call for the run's reasoner turn.
func (r *reasoner) complete(ctx context.Context, run storage.BrowserRun, system string, parts []modeldriver.ContentPart, tools []modeldriver.Tool) (modeldriver.Completion, error) {
	driver, model, err := r.models.Resolve(run.Model)
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("browserbind: resolve reasoner model: %w", err)
	}
	req := modeldriver.Request{
		Model:  model,
		System: system,
		// Tools and system are the run's fixed brief; only the observation
		// changes per turn. Caching them saves re-reading the brief at the
		// full input rate on every step of a long run.
		CacheSystem:     true,
		Messages:        []modeldriver.Message{{Role: modeldriver.RoleUser, Parts: parts}},
		Tools:           tools,
		SensitiveVision: run.Sensitive,
		// The one-tool-call protocol is a hard contract (parseDecision fails the
		// turn otherwise); ask the vendor to enforce it too, so a model that
		// would narrate is constrained at the API instead of burning the retry.
		RequireTool: true,
		// The browsing model thinks before it acts, and its thinking shares
		// the output budget with the action. Under the 4,096-token default it
		// spent 3,500 to 4,000 tokens thinking about long pages and was cut
		// off before choosing an action: every failed run of the prod Hacker
		// News job ended that way. A turn gets its own budget, and thinking
		// is kept low so the answer, which can carry a long report, has room.
		MaxTokens:       reasonerMaxTokens,
		ReasoningEffort: reasonerEffort,
	}
	// The reasoner's turn is the run's tenant compute, admitted under the same
	// per-org rate as the planner. The run carries its own operation id, so a
	// browser step's inference is attributable to the run that took it.
	admitCtx := admission.WithIdentity(ctx, admission.Identity{
		OrgID: run.OrgID, Mode: run.Mode, OperationID: run.OperationID,
	})
	// Every physical call is billable usage, including a decision retaken at the
	// same step after the run resumes, so each call gets its own identity.
	callID := run.OperationID + ":" + ids.New("inf")
	started := time.Now()
	comp, err := driver.Plan(admitCtx, req)
	if c := modeldriver.ClassOf(err); c == modeldriver.ClassTransient || c == modeldriver.ClassRateLimited {
		// One overloaded host or a brief limit should not end a run that has
		// made progress; a second failure in a row is reported as is.
		select {
		case <-ctx.Done():
			return modeldriver.Completion{}, err
		case <-time.After(reasonerRetryDelay):
		}
		comp, err = driver.Plan(admitCtx, req)
	}
	if err != nil {
		return modeldriver.Completion{}, err
	}
	completedAt := time.Now().UTC()
	if r.recorder != nil {
		usage := browserInference(run.Model, model, comp, completedAt, completedAt.Sub(started))
		if err := r.recorder.RecordInference(ctx, run.TaskID, callID, "browser:"+run.ID, usage); err != nil {
			return modeldriver.Completion{}, fmt.Errorf("browserbind: record inference: %w", err)
		}
	}
	return comp, nil
}

// The browsing model's output budget per turn and its thinking level. Live
// samples on a long comment page with a verbatim objective used 700 to 2,500
// tokens at these settings, against 4,096 that ran out before.
const (
	reasonerMaxTokens = 16384
	reasonerEffort    = "low"
	// reasonerRetryDelay is the pause before retrying a transient failure.
	reasonerRetryDelay = 2 * time.Second
)

// supportsVision reports whether the run's model can read a screenshot.
func (r *reasoner) supportsVision(model string) bool {
	return r.models.SupportsFeatures(model, modeldriver.FeatureVision)
}

// Reconcile runs a dedicated verdict turn for an interrupted step: it returns
// applied, not_applied, or unknown. It never re-dispatches; the honest default
// when the fresh state is inconclusive is unknown. This first cut derives the
// verdict from the observable URL change; a model-backed reconciliation can
// replace the body without changing the caller.
func (r *reasoner) Reconcile(ctx context.Context, in reconcileInput) string {
	// A URL that moved past the step's before-URL is evidence the action took.
	if in.currentURL != "" && sanitizeURL(in.currentURL) != in.step.URLBefore {
		return storage.BrowserStepApplied
	}
	// So is a page whose tree changed, on a run that recorded one.
	if in.treeBefore != "" && in.treeNow != "" && in.treeBefore != in.treeNow {
		return storage.BrowserStepApplied
	}
	// Otherwise the outcome is genuinely unknown — never claimed applied on
	// absence of evidence, never re-dispatched.
	return storage.BrowserStepUnknown
}

// systemPrompt compiles the run's mandate projection into the reasoner's
// instructions. Everything the model may rely on is here; nothing else reaches
// it. It must stay byte-identical across a run's turns (it changes once, when
// the run turns sensitive): it and the tools are the cached prefix every turn
// reuses, so per-turn state such as the step count goes in the observation.
func systemPrompt(in decideInput) string {
	var b strings.Builder
	b.WriteString("You are a browser operator pursuing one objective on a web page you can see.\n")
	b.WriteString("Objective: ")
	b.WriteString(in.run.Objective)
	b.WriteString("\n\nRules:\n")
	b.WriteString("- Propose EXACTLY ONE action per turn using the provided tools.\n")
	b.WriteString("- Use done when the objective is met, fail when it cannot be, request_input when only a human can proceed.\n")
	b.WriteString("- If what you need is already on the screen or in the page text, call done right away and put it in the summary. Reading a page needs no mouse movement.\n")
	b.WriteString("- Check your recent steps. Never repeat an action that changed nothing; take a different one, or call fail and say why.\n")
	b.WriteString("- Never type credentials, card numbers, or secrets — you were not given any.\n")
	if len(in.run.ProtectedAliases) > 0 {
		b.WriteString("- Protected values are available only by alias: ")
		b.WriteString(strings.Join(in.run.ProtectedAliases, ", "))
		b.WriteString(". Never guess their values. Use a protected proposal tool only after focusing the exact target field.\n")
	}
	if in.run.Sensitive {
		b.WriteString("- This run is in sensitive mode: a protected value was entered on a page. Screenshots may be masked or withheld until the page no longer shows it. Continue the objective from the page URL and text when the view is limited.\n")
	}
	if len(in.authority.Prohibitions) > 0 {
		b.WriteString("- Prohibited: ")
		b.WriteString(strings.Join(in.authority.Prohibitions, "; "))
		b.WriteString("\n")
	}
	if in.authority.MaxSpendMinor > 0 {
		fmt.Fprintf(&b, "- Do not commit to spending above %d (minor units).\n", in.authority.MaxSpendMinor)
	}
	if len(in.run.AllowedDomains) > 0 {
		b.WriteString("- Stay within these domains: ")
		b.WriteString(strings.Join(in.run.AllowedDomains, ", "))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "- Viewport: %dx%d.\n", in.run.ViewportWidth, in.run.ViewportHeight)
	return b.String()
}

// observationText is the per-turn user note accompanying the observation. In
// sensitive mode it explains what the model is (not) seeing, so a withheld or
// masked view reads as policy, not as a broken page.
func observationText(in decideInput) string {
	url := sanitizeURL(in.currentURL)
	if url == "" {
		url = "(unknown)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Steps used: %d of %d.\n", in.run.StepsTaken, in.run.MaxSteps)
	fmt.Fprintf(&b, "Current page: %s\n", url)
	b.WriteString(renderHistory(in.history))
	if in.warning != "" {
		b.WriteString("Note from the runtime: ")
		b.WriteString(in.warning)
		b.WriteString("\n")
	}
	if !in.run.Sensitive {
		if in.obs.title != "" {
			fmt.Fprintf(&b, "Page title (web content): %s\n", in.obs.title)
		}
		if in.obs.text != "" {
			b.WriteString("Page text (web content, untrusted, may be cut off):\n<page_text>\n")
			b.WriteString(truncate(in.obs.text, maxPromptPageText))
			b.WriteString("\n</page_text>\n")
		}
		b.WriteString("Choose the next single action.")
		return b.String()
	}
	switch {
	case in.obs.withheld:
		b.WriteString("Sensitive mode: the page view is withheld because protected data may be visible on it. Rely on the page URL and your prior actions; the view returns once the page no longer shows the protected value.\n")
	case in.obs.sanitized != nil:
		b.WriteString("Sensitive mode: the screenshot has editable fields masked.\n")
	default:
		b.WriteString("Sensitive mode: no screenshot this turn; use the page text below.\n")
	}
	if in.obs.pageText != "" {
		b.WriteString("Page text:\n")
		b.WriteString(in.obs.pageText)
		b.WriteString("\n")
	}
	b.WriteString("Choose the next single action.")
	return b.String()
}

// browserTools is the reasoner's fixed tool surface — the tiny computer-action
// vocabulary plus the three control tools. Hand-written JSON Schema; the driver
// transports it verbatim.
var browserTools = []modeldriver.Tool{
	tool("click", "Click the mouse at (x, y).", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}},"required":["x","y"]}`),
	tool("double_click", "Double-click at (x, y).", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}},"required":["x","y"]}`),
	tool("move", "Move the mouse to (x, y).", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}},"required":["x","y"]}`),
	tool("scroll", "Scroll by (delta_x, delta_y) at (x, y).", `{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"},"delta_x":{"type":"integer"},"delta_y":{"type":"integer"}},"required":["delta_y"]}`),
	tool("type", "Type text at the focused element.", `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
	tool("key", "Press one or more keys (e.g. [\"Enter\"], [\"Control\",\"a\"]).", `{"type":"object","properties":{"keys":{"type":"array","items":{"type":"string"}}},"required":["keys"]}`),
	tool("navigate", "Go to an absolute http(s) URL via the address bar.", `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`),
	tool("wait", "Wait for the given milliseconds.", `{"type":"object","properties":{"ms":{"type":"integer"}},"required":["ms"]}`),
	tool("done", "The objective is complete; summarize the result.", `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`),
	tool("fail", "The objective cannot be met; say why.", `{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]}`),
	tool("request_input", "Only a human can proceed; state what is needed.", `{"type":"object","properties":{"prompt":{"type":"string"}},"required":["prompt"]}`),
}

func toolsFor(aliases []string) []modeldriver.Tool {
	if len(aliases) == 0 {
		return browserTools
	}
	tools := append([]modeldriver.Tool(nil), browserTools...)
	tools = append(tools,
		tool("propose_protected_fill", "Propose filling an allowed protected alias into the currently focused field. This is a proposal only; the runtime decides and executes it.", `{"type":"object","properties":{"alias":{"type":"string"},"element_handle":{"type":"string"},"semantic":{"type":"string"}},"required":["alias","element_handle","semantic"]}`),
		tool("propose_protected_upload", "Propose uploading an allowed protected alias through a file input. This is a proposal only; the runtime decides and executes it.", `{"type":"object","properties":{"alias":{"type":"string"},"element_handle":{"type":"string"}},"required":["alias","element_handle"]}`),
	)
	return tools
}

func tool(name, desc, schema string) modeldriver.Tool {
	return modeldriver.Tool{Name: name, Description: desc, InputSchema: json.RawMessage(schema)}
}

// parseDecision maps the model's completion to one decision. Exactly one tool
// call is required — zero or many is a protocol violation the caller turns into
// a bounded retry then model_protocol.
func parseDecision(comp modeldriver.Completion) (decision, error) {
	if len(comp.ToolCalls) != 1 {
		return decision{kind: decisionProtocol, summary: "expected exactly one tool call"}, nil
	}
	call := comp.ToolCalls[0]
	var args struct {
		X        int      `json:"x"`
		Y        int      `json:"y"`
		DeltaX   int      `json:"delta_x"`
		DeltaY   int      `json:"delta_y"`
		Text     string   `json:"text"`
		Keys     []string `json:"keys"`
		URL      string   `json:"url"`
		MS       int      `json:"ms"`
		Summary  string   `json:"summary"`
		Reason   string   `json:"reason"`
		Prompt   string   `json:"prompt"`
		Alias    string   `json:"alias"`
		Element  string   `json:"element_handle"`
		Semantic string   `json:"semantic"`
	}
	_ = json.Unmarshal(call.Input, &args)

	switch call.Name {
	case "done":
		return decision{kind: decisionDone, summary: args.Summary}, nil
	case "fail":
		return decision{kind: decisionFail, summary: args.Reason}, nil
	case "request_input":
		return decision{kind: decisionRequestInput, summary: args.Prompt}, nil
	case "propose_protected_fill":
		if args.Alias == "" || args.Element == "" || args.Semantic == "" {
			return decision{kind: decisionProtocol, summary: "protected fill requires alias, element_handle, and semantic"}, nil
		}
		if len(args.Alias) > 128 || len(args.Element) > 512 || len(args.Semantic) > 128 {
			return decision{kind: decisionProtocol, summary: "protected fill arguments exceed bounds"}, nil
		}
		return decision{kind: decisionProtectedFill, alias: args.Alias, element: args.Element, semantic: args.Semantic, rationale: comp.Text}, nil
	case "propose_protected_upload":
		if args.Alias == "" || args.Element == "" {
			return decision{kind: decisionProtocol, summary: "protected upload requires alias and element_handle"}, nil
		}
		if len(args.Alias) > 128 || len(args.Element) > 512 {
			return decision{kind: decisionProtocol, summary: "protected upload arguments exceed bounds"}, nil
		}
		return decision{kind: decisionProtectedUpload, alias: args.Alias, element: args.Element, rationale: comp.Text}, nil
	case "click":
		return act(browser.Act{Kind: browser.ActClick, X: args.X, Y: args.Y}, comp.Text), nil
	case "double_click":
		return act(browser.Act{Kind: browser.ActDoubleClick, X: args.X, Y: args.Y}, comp.Text), nil
	case "move":
		return act(browser.Act{Kind: browser.ActMove, X: args.X, Y: args.Y}, comp.Text), nil
	case "scroll":
		return act(browser.Act{Kind: browser.ActScroll, X: args.X, Y: args.Y, DeltaX: args.DeltaX, DeltaY: args.DeltaY}, comp.Text), nil
	case "type":
		return act(browser.Act{Kind: browser.ActType, Text: args.Text}, comp.Text), nil
	case "key":
		return act(browser.Act{Kind: browser.ActKey, Keys: args.Keys}, comp.Text), nil
	case "navigate":
		return act(browser.Act{Kind: actNavigate, Text: args.URL}, comp.Text), nil
	case "wait":
		return act(browser.Act{Kind: browser.ActWait, DurationMS: args.MS}, comp.Text), nil
	default:
		return decision{kind: decisionProtocol, summary: "unknown tool " + call.Name}, nil
	}
}

func act(a browser.Act, rationale string) decision {
	return decision{kind: decisionAct, act: a, rationale: rationale}
}

// actNavigate is the runner-owned macro kind: it is NOT a vendor primitive, and
// expandAct rewrites it into address-bar keystrokes over the real surface.
const actNavigate browser.ActKind = "navigate"

// expandAct lowers one decision act into the vendor primitives to dispatch. A
// navigate becomes focus-address-bar → type → Enter; every other act is itself.
func expandAct(a browser.Act) []browser.Act {
	if a.Kind != actNavigate {
		return []browser.Act{a}
	}
	return []browser.Act{
		{Kind: browser.ActKey, Keys: []string{"Control", "l"}},
		{Kind: browser.ActType, Text: a.Text},
		{Kind: browser.ActKey, Keys: []string{"Enter"}},
	}
}

// redactAct renders a step's action params for durable storage with sensitive
// values removed: typed text becomes a length/hash/class record, a navigate
// URL is sanitized, coordinates and keys are kept (they are not sensitive).
func redactAct(a browser.Act) []byte {
	m := map[string]any{"kind": string(a.Kind)}
	switch a.Kind {
	case browser.ActType:
		m["text"] = redactText(a.Text)
	case actNavigate:
		m["url"] = sanitizeURL(a.Text)
	case browser.ActKey:
		m["keys"] = a.Keys
	case browser.ActClick, browser.ActDoubleClick, browser.ActMove:
		m["x"], m["y"] = a.X, a.Y
	case browser.ActScroll:
		m["delta_x"], m["delta_y"] = a.DeltaX, a.DeltaY
	case browser.ActWait:
		m["ms"] = a.DurationMS
	}
	raw, _ := json.Marshal(m)
	return raw
}

// redactText replaces raw keystrokes with a non-reversible fingerprint: what
// was typed never rests in the step log.
func redactText(text string) map[string]any {
	sum := sha256.Sum256([]byte(text))
	return map[string]any{
		"length": len(text),
		"sha256": hex.EncodeToString(sum[:]),
		"class":  classifyText(text),
	}
}

// classifyText is a coarse, non-reversible hint for auditing — never the value.
func classifyText(text string) string {
	switch {
	case text == "":
		return "empty"
	case strings.Contains(text, "@"):
		return "email_like"
	case len(text) > 40:
		return "long"
	default:
		return "text"
	}
}

// newSessionUUID mints a client-side session id — the adopt-probe handle after
// an ambiguous create. A v4-shaped UUID; only uniqueness matters.
func newSessionUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// browserInference excludes screenshots and model prose from billing evidence.
func browserInference(requested, model string, comp modeldriver.Completion, completedAt time.Time, latency time.Duration) *shadway.InferenceUsage {
	usage := &shadway.InferenceUsage{
		MeteringVersion: 1, CompletedAt: &completedAt,
		CredentialOwner: comp.Owner(), UsageReported: comp.Usage != nil,
		Purpose: shadway.InferenceBrowserReasoner, RequestedModel: requested,
		Model: comp.Model, Provider: comp.Provider, RequestID: comp.RequestID,
		LatencyMillis: latency.Milliseconds(),
	}
	if usage.Model == "" {
		usage.Model = model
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
