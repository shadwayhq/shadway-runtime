package browserbind

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// The element-ref reasoner. The model reads the page as an accessibility tree
// (- button "Place order" [ref=e14]) and acts by ref, copying the target's
// role and name verbatim. The runtime checks that copy against the element the
// ref resolves to before anything is claimed, and the driver re-checks the
// guard's digest before it acts, so a wrong ref never becomes a wrong click.

// Tool names the element-ref reasoner offers.
const (
	toolClick         = "click"
	toolType          = "type"
	toolSelect        = "select"
	toolPress         = "press"
	toolScroll        = "scroll"
	toolNavigate      = "navigate"
	toolBack          = "back"
	toolSwitchTab     = "switch_tab"
	toolDialog        = "dialog"
	toolReadText      = "read_text"
	toolCapture       = "capture"
	toolWaitFor       = "wait_for"
	toolLook          = "look"
	toolProtectedFill = "protected_fill"
)

const (
	// maxPromptTree bounds the snapshot sent per turn. browserd already scopes
	// it to the viewport; this is a backstop against a pathological page.
	maxPromptTree = 30000
	// maxPromptReadText bounds a read_text result shown on the next turn.
	maxPromptReadText = 12000
	// maxTargetName bounds the name the model copies; accessible names are
	// clipped well below this by the browser.
	maxTargetName = 512
)

// pageDecision is one element-ref act, as the model chose it.
type pageDecision struct {
	// tool is the tool the model called.
	tool string
	act  browser.RefAct
	// role and name are the model's verbatim copy of its target, checked
	// against the element the ref resolves to.
	role string
	name string
	// step is the model's words for the part of the work this act belongs
	// to, shown to people watching. Untrusted model text, plain text only.
	step string
	// label names a capture: what the saved page text is.
	label string
	// skipped counts further tool calls sent in the same answer and not run.
	skipped int
}

// pageDecideInput is what the element-ref reasoner sees for one step.
type pageDecideInput struct {
	run       storage.BrowserRun
	authority TaskAuthority
	obs       browser.Observation
	history   []stepRecord
	// warning is the governor's or the target check's note for this turn.
	warning string
	// pageText is the result of the model's last read_text, shown once.
	pageText string
	vision   bool
	// withheld reports that a sensitive run's page could not be proven clean,
	// so the model gets the address and nothing read from the page.
	withheld bool
	// notes are what people watching told Shadway, oldest first.
	notes []string
}

// DecidePage runs one element-ref planning turn.
func (r *reasoner) DecidePage(ctx context.Context, in pageDecideInput) (decision, error) {
	parts := []modeldriver.ContentPart{{Type: modeldriver.PartText, Text: pageObservationText(in)}}
	if len(in.obs.Screenshot) > 0 && !in.run.Sensitive {
		parts = append(parts, modeldriver.ContentPart{Type: modeldriver.PartImage, MediaType: "image/png", Data: in.obs.Screenshot})
	}
	comp, err := r.complete(ctx, in.run, pageSystemPrompt(in), parts, pageToolsFor(in.run.ProtectedAliases, in.vision))
	if err != nil {
		return decision{}, err
	}
	dec := parsePageDecision(comp)
	dec.turn = shapeOf(comp)
	return dec, nil
}

// pageSystemPrompt compiles the run's mandate projection into the element-ref
// reasoner's instructions. It must stay byte-identical across a run's turns
// (it changes once, when the run turns sensitive): it and the tools are the
// cached prefix every turn reuses, so anything that changes per turn (the
// step count, the page) goes in the observation.
func pageSystemPrompt(in pageDecideInput) string {
	var b strings.Builder
	b.WriteString("You are a browser operator pursuing one objective on a web page.\n")
	b.WriteString("Objective: ")
	b.WriteString(in.run.Objective)
	b.WriteString("\n")
	if in.run.StartURL != "" {
		b.WriteString("Start page: ")
		b.WriteString(sanitizeURL(in.run.StartURL))
		b.WriteString("\n")
	}
	b.WriteString("\nYou see the page as an accessibility tree, one element per line, like:\n")
	b.WriteString("  - button \"Place order\" [ref=e14]\n")
	b.WriteString("\nRules:\n")
	b.WriteString("- Propose EXACTLY ONE action per turn using the provided tools.\n")
	b.WriteString("- Act on elements by ref. Copy the element's role and name EXACTLY as the tree shows them; the runtime refuses an action whose role or name does not match its ref.\n")
	b.WriteString("- Refs are valid only for the tree you were just shown.\n")
	b.WriteString("- The tree covers the visible part of the page. Scroll to see more, or use read_text to read the whole page's text.\n")
	b.WriteString("- The runtime shows you the tree only after the page stops changing, and says so when it had not. Do not wait for loading or layout to settle; use wait_for only for something you expect to appear later, such as search results or a confirmation.\n")
	b.WriteString("- The tree is the authority on what is on the page. You cannot measure positions or track movement; do not try.\n")
	b.WriteString("- Use done when the objective is met, fail when it cannot be, request_input when only a human can proceed.\n")
	b.WriteString("- If what you need is already in the tree or the page text, call done right away.\n")
	b.WriteString("- When the objective asks for text from the page (comments, a table, terms, a message), save it with capture, one element by ref or the whole page, then call done and say what you captured. Never retype page text into done: captured text goes with your report exactly as the page has it.\n")
	b.WriteString("- Check your recent steps. Never repeat an action that changed nothing; take a different one, or call fail and say why.\n")
	b.WriteString("- When a dialog is open, answer it with the dialog tool before anything else.\n")
	b.WriteString("- With every action, set step to the part of the work it belongs to, in a few plain words a person would understand, like \"Filling in Jun's home address\". Use the same words for every action in that part: people watching see one line per part, not every click.\n")
	b.WriteString("- Never type credentials, card numbers, or secrets — you were not given any.\n")
	if len(in.run.ProtectedAliases) > 0 {
		b.WriteString("- Protected values are available only by alias: ")
		b.WriteString(strings.Join(in.run.ProtectedAliases, ", "))
		b.WriteString(". Never guess their values. Use protected_fill with the target field's ref; the runtime decides and fills it.\n")
	}
	if in.run.Sensitive {
		b.WriteString("- This run is in sensitive mode: a protected value was entered. Field contents are redacted and page text is withheld.\n")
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
	return b.String()
}

// maxNoteChars matches the 500-character limit a note is stored under.
const maxNoteChars = 500

// pageObservationText is the per-turn note: where the model is, what it did,
// and the page as a tree. Everything read from the page is marked untrusted.
func pageObservationText(in pageDecideInput) string {
	url := sanitizeURL(in.obs.URL)
	if url == "" {
		url = "(unknown)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Steps used: %d of %d.\n", in.run.StepsTaken, in.run.MaxSteps)
	fmt.Fprintf(&b, "Current page: %s\n", url)
	if len(in.obs.Tabs) > 1 {
		b.WriteString("Open tabs (web content):\n")
		for _, t := range in.obs.Tabs {
			mark := " "
			if t.Active {
				mark = "*"
			}
			fmt.Fprintf(&b, "  %s %s %q %s\n", mark, t.ID, truncate(t.Title, 80), sanitizeURL(t.URL))
		}
	}
	if in.obs.PopupFollowed {
		b.WriteString("Your last action opened a new tab; you are now on it.\n")
	}
	b.WriteString(renderHistory(in.history))
	if len(in.notes) > 0 {
		// People on the job's side wrote these, not the page, so they are not
		// marked untrusted. They steer how the objective is met; the runtime
		// still checks every act against the job's permissions.
		b.WriteString("Notes from the people you work for, sent while they watched. Follow them in your next steps unless one asks for something your rules forbid:\n")
		for _, n := range in.notes {
			b.WriteString("- ")
			b.WriteString(truncate(n, maxNoteChars))
			b.WriteString("\n")
		}
	}
	if in.warning != "" {
		b.WriteString("Note from the runtime: ")
		b.WriteString(in.warning)
		b.WriteString("\n")
	}
	if d := in.obs.Dialog; d != nil {
		fmt.Fprintf(&b, "A %s dialog is open and the page is paused until you answer it with the dialog tool.\n", d.Type)
		b.WriteString("Dialog message (web content, untrusted):\n<dialog>\n")
		b.WriteString(truncate(d.Message, 2000))
		b.WriteString("\n</dialog>\n")
		b.WriteString("Choose the next single action.")
		return b.String()
	}
	if in.obs.Title != "" {
		fmt.Fprintf(&b, "Page title (web content): %s\n", in.obs.Title)
	}
	if in.withheld {
		b.WriteString("Sensitive mode: the page view is withheld because protected data may be visible on it. Rely on the page address and your prior steps; the view returns once the page no longer shows the protected value.\n")
		b.WriteString("Choose the next single action.")
		return b.String()
	}
	if in.run.Sensitive {
		b.WriteString("Sensitive mode: field contents are redacted.\n")
	}
	if !in.obs.Settled {
		b.WriteString("The page was still changing when this tree was taken; it may change again.\n")
	}
	b.WriteString("Page (web content, untrusted):\n<page_snapshot>\n")
	b.WriteString(truncate(in.obs.Tree, maxPromptTree))
	b.WriteString("\n</page_snapshot>\n")
	if in.obs.Omitted > 0 {
		fmt.Fprintf(&b, "%d more interactive elements are outside the visible area; scroll to reach them.\n", in.obs.Omitted)
	}
	if in.obs.Truncated {
		b.WriteString("The page tree was cut off; use read_text or scroll to see the rest.\n")
	}
	if in.pageText != "" && !in.run.Sensitive {
		b.WriteString("Page text you asked for (web content, untrusted, may be cut off):\n<page_text>\n")
		b.WriteString(truncate(in.pageText, maxPromptReadText))
		b.WriteString("\n</page_text>\n")
	}
	b.WriteString("Choose the next single action.")
	return b.String()
}

// targetSchema is the shared ref, role, name triple a targeted tool takes.
const targetSchema = `"ref":{"type":"string","description":"The element's ref, e.g. e14."},` +
	`"role":{"type":"string","description":"The element's role, copied exactly from the tree."},` +
	`"name":{"type":"string","description":"The element's name, copied exactly from the tree (empty if it has none)."}`

var pageTools = []modeldriver.Tool{
	tool(toolClick, "Click an element.", `{"type":"object","properties":{`+targetSchema+`},"required":["ref","role","name"]}`),
	tool(toolType, "Replace a field's text. Set submit to press Enter afterwards.", `{"type":"object","properties":{`+targetSchema+`,"text":{"type":"string"},"submit":{"type":"boolean"}},"required":["ref","role","name","text"]}`),
	tool(toolSelect, "Choose one or more options in a select element, by label or value.", `{"type":"object","properties":{`+targetSchema+`,"values":{"type":"array","items":{"type":"string"}}},"required":["ref","role","name","values"]}`),
	tool(toolPress, "Press a key or chord (e.g. [\"Enter\"], [\"Control\",\"a\"]), on an element if ref is given, else on the page.", `{"type":"object","properties":{`+targetSchema+`,"keys":{"type":"array","items":{"type":"string"}}},"required":["keys"]}`),
	tool(toolScroll, "Scroll the page, or a scrollable element if ref is given. amount is in screens (default 0.8).", `{"type":"object","properties":{`+targetSchema+`,"direction":{"type":"string","enum":["up","down","left","right"]},"amount":{"type":"number"}},"required":["direction"]}`),
	tool(toolNavigate, "Open an absolute http(s) URL.", `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}`),
	tool(toolBack, "Go back to the previous page.", `{"type":"object","properties":{}}`),
	tool(toolSwitchTab, "Switch to an open tab by its id.", `{"type":"object","properties":{"tab_id":{"type":"string"}},"required":["tab_id"]}`),
	tool(toolDialog, "Answer the open dialog: accept or dismiss. text answers a prompt dialog.", `{"type":"object","properties":{"action":{"type":"string","enum":["accept","dismiss"]},"text":{"type":"string"}},"required":["action"]}`),
	tool(toolReadText, "Read the visible text of the whole page, or of one element if ref is given.", `{"type":"object","properties":{"ref":{"type":"string"}}}`),
	tool(toolCapture, "Save the page's own text for your result: one element by ref (a comment, a table, a section), or the whole page without one. It goes with your result exactly as written on the page, so never retype page text into done; capture it, then say in done what you captured.", `{"type":"object","properties":{"ref":{"type":"string"},"label":{"type":"string","description":"What this text is, e.g. Comment by skolos."}},"required":["label"]}`),
	tool(toolWaitFor, "Wait for text you expect to appear later (up to ms), or for ms milliseconds. Not needed for page loads or layout shifts; the runtime already waits for those.", `{"type":"object","properties":{"text":{"type":"string"},"ms":{"type":"integer"}}}`),
	tool("done", "The objective is complete; report the result in your own words, within 6,000 characters. Page text the objective asks for goes in with capture, not here: the page's own words go with your report.", `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`),
	tool("fail", "The objective cannot be met; say why.", `{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]}`),
	tool("request_input", "Only a human can proceed; state what is needed.", `{"type":"object","properties":{"prompt":{"type":"string"}},"required":["prompt"]}`),
}

// pageToolsFor adds look for a model that can read images, and protected_fill
// for a run with protected aliases.
func pageToolsFor(aliases []string, vision bool) []modeldriver.Tool {
	tools := append([]modeldriver.Tool(nil), pageTools...)
	if vision {
		tools = append(tools, tool(toolLook, "Take a screenshot, only when the tree cannot show what you need (a canvas, a chart, an image's content). You see it next turn.", `{"type":"object","properties":{}}`))
	}
	if len(aliases) > 0 {
		tools = append(tools, tool(toolProtectedFill,
			"Propose filling a field with a protected value by alias. This is a proposal only; the runtime decides and fills it without showing you the value.",
			`{"type":"object","properties":{"alias":{"type":"string"},`+targetSchema+`,"semantic":{"type":"string","description":"What the field is for, e.g. password or card number."}},"required":["alias","ref","role","name","semantic"]}`))
	}
	for i, t := range tools {
		if t.Name != "done" && t.Name != "fail" && t.Name != "request_input" {
			tools[i] = withStep(t)
		}
	}
	return tools
}

// stepSchema is the optional step property every action tool takes. It is
// optional so a model that leaves it out is never refused; the runtime then
// keeps the act under the step before it.
const stepSchema = `{"type":"string","description":"The part of the work this action belongs to, in a few plain words, e.g. Filling in Jun's home address. Same words for every action in that part."}`

// withStep adds the step property to an action tool's schema.
func withStep(t modeldriver.Tool) modeldriver.Tool {
	var schema map[string]json.RawMessage
	if json.Unmarshal(t.InputSchema, &schema) != nil {
		return t
	}
	props := map[string]json.RawMessage{}
	if raw, ok := schema["properties"]; ok && json.Unmarshal(raw, &props) != nil {
		return t
	}
	props["step"] = json.RawMessage(stepSchema)
	raw, err := json.Marshal(props)
	if err != nil {
		return t
	}
	schema["properties"] = raw
	out, err := json.Marshal(schema)
	if err != nil {
		return t
	}
	t.InputSchema = out
	return t
}

// parsePageDecision maps the model's completion to one decision. Exactly one
// tool call is required, with one exception: a model asked to save several
// comments tends to send a capture for each at once. Capturing changes
// nothing on the page, so the first is taken and the model is told to send
// the rest, instead of refusing a turn that was going the right way.
// parsePageDecision takes the answer's first tool call. A model that sends
// several in one answer means them in order, so the first is the one it wants
// now; the rest are dropped unrun and the model is told. Refusing the whole
// answer cost a model turn each time, and on prod three in a row ended runs
// that were on the right page.
func parsePageDecision(comp modeldriver.Completion) decision {
	if len(comp.ToolCalls) == 0 {
		return decision{kind: decisionProtocol, summary: toolCountSummary(comp)}
	}
	dec := parseOneCall(comp)
	dec.page.skipped = len(comp.ToolCalls) - 1
	return dec
}

func parseOneCall(comp modeldriver.Completion) decision {
	call := comp.ToolCalls[0]
	var args struct {
		Ref       string   `json:"ref"`
		Role      string   `json:"role"`
		Name      string   `json:"name"`
		Text      string   `json:"text"`
		Submit    bool     `json:"submit"`
		Values    []string `json:"values"`
		Keys      []string `json:"keys"`
		Direction string   `json:"direction"`
		Amount    float64  `json:"amount"`
		URL       string   `json:"url"`
		TabID     string   `json:"tab_id"`
		Action    string   `json:"action"`
		MS        int      `json:"ms"`
		Summary   string   `json:"summary"`
		Reason    string   `json:"reason"`
		Prompt    string   `json:"prompt"`
		Alias     string   `json:"alias"`
		Semantic  string   `json:"semantic"`
		Step      string   `json:"step"`
		Label     string   `json:"label"`
	}
	_ = json.Unmarshal(call.Input, &args)
	if len(args.Name) > maxTargetName || len(args.Role) > 64 || len(args.Ref) > 32 {
		return decision{kind: decisionProtocol, summary: "target arguments exceed bounds"}
	}

	page := func(a browser.RefAct) decision {
		a.Ref, a.Expect = args.Ref, browser.ElementDigest{}
		return decision{kind: decisionPage, rationale: comp.Text, page: pageDecision{tool: call.Name, act: a, role: args.Role, name: args.Name, step: args.Step}}
	}
	needsRef := func() bool { return args.Ref != "" && args.Role != "" }

	switch call.Name {
	case "done":
		return decision{kind: decisionDone, summary: args.Summary}
	case "fail":
		return decision{kind: decisionFail, summary: args.Reason}
	case "request_input":
		return decision{kind: decisionRequestInput, summary: args.Prompt}
	case toolClick:
		if !needsRef() {
			return decision{kind: decisionProtocol, summary: "click requires ref, role, and name"}
		}
		return page(browser.RefAct{Kind: browser.RefClick})
	case toolType:
		if !needsRef() {
			return decision{kind: decisionProtocol, summary: "type requires ref, role, and name"}
		}
		return page(browser.RefAct{Kind: browser.RefType, Text: args.Text, Submit: args.Submit})
	case toolSelect:
		if !needsRef() || len(args.Values) == 0 {
			return decision{kind: decisionProtocol, summary: "select requires ref, role, name, and values"}
		}
		return page(browser.RefAct{Kind: browser.RefSelect, Values: args.Values})
	case toolPress:
		if len(args.Keys) == 0 {
			return decision{kind: decisionProtocol, summary: "press requires keys"}
		}
		return page(browser.RefAct{Kind: browser.RefPress, Keys: args.Keys})
	case toolScroll:
		return page(browser.RefAct{Kind: browser.RefScroll, Direction: args.Direction, Amount: args.Amount})
	case toolNavigate:
		return page(browser.RefAct{Kind: browser.RefNavigate, URL: args.URL})
	case toolBack:
		return page(browser.RefAct{Kind: browser.RefBack})
	case toolSwitchTab:
		if args.TabID == "" {
			return decision{kind: decisionProtocol, summary: "switch_tab requires tab_id"}
		}
		return page(browser.RefAct{Kind: browser.RefSwitchTab, TabID: args.TabID})
	case toolDialog:
		if args.Action != "accept" && args.Action != "dismiss" {
			return decision{kind: decisionProtocol, summary: "dialog requires action accept or dismiss"}
		}
		return page(browser.RefAct{Kind: browser.RefDialog, Accept: args.Action == "accept", DialogText: args.Text})
	case toolWaitFor:
		return page(browser.RefAct{Kind: browser.RefWait, WaitText: args.Text, Wait: time.Duration(args.MS) * time.Millisecond})
	case toolReadText, toolLook:
		return decision{kind: decisionPage, rationale: comp.Text, page: pageDecision{tool: call.Name, act: browser.RefAct{Ref: args.Ref}}}
	case toolCapture:
		if len(args.Label) > 200 {
			return decision{kind: decisionProtocol, summary: "capture label exceeds bounds"}
		}
		return decision{kind: decisionPage, rationale: comp.Text, page: pageDecision{tool: call.Name, act: browser.RefAct{Ref: args.Ref}, label: args.Label, step: args.Step}}
	case toolProtectedFill:
		if args.Alias == "" || !needsRef() || args.Semantic == "" {
			return decision{kind: decisionProtocol, summary: "protected_fill requires alias, ref, role, name, and semantic"}
		}
		if len(args.Alias) > 128 || len(args.Semantic) > 128 {
			return decision{kind: decisionProtocol, summary: "protected_fill arguments exceed bounds"}
		}
		return decision{
			kind: decisionProtectedFill, alias: args.Alias, element: args.Ref, semantic: args.Semantic, rationale: comp.Text,
			page: pageDecision{tool: call.Name, act: browser.RefAct{Kind: browser.RefType, Ref: args.Ref}, role: args.Role, name: args.Name, step: args.Step},
		}
	default:
		return decision{kind: decisionProtocol, summary: "unknown tool " + call.Name}
	}
}

// targetMatches compares the model's copy of a target with the element its
// ref resolves to: whitespace collapsed, case ignored. Models paraphrase; a
// case or spacing slip is not a different element, a different word is.
func targetMatches(role, name string, el browser.ElementInfo) bool {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	return norm(role) == norm(el.Role) && norm(name) == norm(el.Name)
}

// pageTarget renders a ref target for the step history: button "Place order".
func pageTarget(role, name string) string {
	if name == "" {
		return role
	}
	return fmt.Sprintf("%s %q", role, truncate(name, 80))
}

// toolCountSummary says what came back instead of one tool call, so a slip
// can be told apart afterwards: none (prose, or a reply cut off at its token
// limit) or several (a model batching its actions). Names only, never input.
func toolCountSummary(comp modeldriver.Completion) string {
	names := make([]string, 0, len(comp.ToolCalls))
	for _, c := range comp.ToolCalls {
		names = append(names, c.Name)
	}
	out := fmt.Sprintf("expected exactly one tool call, got %d", len(comp.ToolCalls))
	if len(names) > 0 {
		out += " (" + strings.Join(names, ", ") + ")"
	}
	if comp.StopReason != "" {
		out += ", stop: " + string(comp.StopReason)
	}
	return out
}
