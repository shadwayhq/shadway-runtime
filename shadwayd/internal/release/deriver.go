package release

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// defaultDeriverMaxTokens bounds a derivation response. The answer is a single
// bounded value plus a sufficiency flag; the budget is generous enough for a model
// to reason first without room to narrate the source data back.
const defaultDeriverMaxTokens = 1024

// ModelSource resolves which model derives a task's facts. It is a port, not a fixed
// model id, mirroring the verifier: today the task's own agent model, a dedicated
// model later, without the deriver knowing how the choice is made.
type ModelSource interface {
	ModelFor(ctx context.Context, taskID string) (string, error)
}

// DeriverConfig tunes the model deriver.
type DeriverConfig struct {
	// MaxTokens caps each derivation response; <= 0 uses the default.
	MaxTokens int
}

// ModelDeriver answers a purpose's question from restricted source data with one
// trusted, private model call. It is the tier-2 derivation the gate uses when no
// direct release or deterministic projection applies. It runs entirely inside
// Shadway: the source data reaches this model, never the external recipient, and only
// the bounded answer it returns is eligible to cross the boundary — after the gate
// coerces it to the declared shape.
type ModelDeriver struct {
	registry *modeldriver.Registry
	models   ModelSource
	cfg      DeriverConfig
}

var _ Deriver = (*ModelDeriver)(nil)

// NewModelDeriver builds the deriver over a driver registry and a model source. Both
// are required.
func NewModelDeriver(registry *modeldriver.Registry, models ModelSource, cfg DeriverConfig) (*ModelDeriver, error) {
	if registry == nil {
		return nil, fmt.Errorf("release: driver registry is required")
	}
	if models == nil {
		return nil, fmt.Errorf("release: model source is required")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = defaultDeriverMaxTokens
	}
	return &ModelDeriver{registry: registry, models: models, cfg: cfg}, nil
}

// Derive makes one model call that answers the question from the source and returns
// the raw value and whether the source was sufficient. It does not coerce the value
// to the bounded shape; the gate does that, so the safety boundary stays in one
// place. An infrastructure failure returns an error; a response with no usable answer
// is reported as insufficient, not an error, so the gate blocks rather than releasing
// a guess.
func (m *ModelDeriver) Derive(ctx context.Context, taskID string, p Purpose, source map[string]any) (any, bool, error) {
	model, err := m.models.ModelFor(ctx, taskID)
	if err != nil {
		return nil, false, fmt.Errorf("release: resolve model: %w", err)
	}
	driver, vendorModel, err := m.registry.Resolve(model)
	if err != nil {
		return nil, false, fmt.Errorf("release: %w", err)
	}

	req := modeldriver.Request{
		Model:     vendorModel,
		System:    deriverSystemPrompt,
		Messages:  []modeldriver.Message{{Role: modeldriver.RoleUser, Content: renderDerivation(p, source)}},
		Tools:     []modeldriver.Tool{answerTool},
		MaxTokens: m.cfg.MaxTokens,
		SessionID: taskID,
	}
	// The release gate supplies the invocation-scoped identity. Replacing it
	// here with the task ID would collide across distinct derivations.
	comp, err := driver.Plan(ctx, req)
	if err != nil {
		return nil, false, fmt.Errorf("release: model call: %w", err)
	}
	// A truncated response may have started an answer it never finished; do not read a
	// partial value. Treat it as insufficient so the gate blocks.
	if comp.StopReason == modeldriver.StopMaxTokens {
		return nil, false, nil
	}
	return parseAnswer(comp)
}

// deriverSystemPrompt casts the model as a careful analyst that answers ONLY the one
// question, with the smallest possible value, and refuses when the data does not
// answer it. The framing matters: the model is handling the user's private data and
// must return the minimum fact, never restate the underlying data.
const deriverSystemPrompt = `You extract a single, minimal fact from a user's private data to answer one specific question for an outside party. You are handling confidential information: the outside party must receive ONLY the narrow answer, never the underlying data.

Rules:
- Answer ONLY the question asked. Do not add context, explanation, or any other detail.
- Return the smallest value that answers it: a yes/no, a single number, a single date, one choice, or one short identifier.
- Never restate, summarize, or quote the private data.
- If the data does not clearly answer the question, set sufficient to false. Do not guess.

Call the "answer" tool exactly once.`

// answerTool forces the derivation through a tool call so the answer is
// machine-readable and the model cannot narrate the source back in prose. The value
// is left as a free JSON scalar here; the gate coerces it to the declared bounded
// shape and rejects anything that does not fit.
var answerTool = modeldriver.Tool{
	Name:        "answer",
	Description: "Record the single minimal fact that answers the question, or that the data is insufficient.",
	InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "sufficient": {"type": "boolean", "description": "True only if the data clearly answers the question."},
    "answer": {"description": "The minimal value answering the question: a boolean, number, date, one choice, or a short identifier. Omit when insufficient."}
  },
  "required": ["sufficient"]
}`),
}

// renderDerivation lays out the question and the private source data for the model.
// The source goes in verbatim as JSON: the model needs it to derive the answer, and
// it never leaves Shadway — only the model's bounded answer can cross.
func renderDerivation(p Purpose, source map[string]any) string {
	var b strings.Builder
	b.WriteString("# Question to answer\n")
	b.WriteString(p.Question)
	b.WriteString("\n")
	if p.Expect != "" {
		fmt.Fprintf(&b, "\nExpected answer form: %s", p.Expect)
		if p.Expect == ShapeEnum && len(p.Enum) > 0 {
			fmt.Fprintf(&b, " (one of: %s)", strings.Join(p.Enum, ", "))
		}
		b.WriteString("\n")
	}
	b.WriteString("\n# Private data (do not repeat any of this to the outside party)\n")
	if data, err := json.MarshalIndent(source, "", "  "); err == nil {
		b.Write(data)
	}
	b.WriteString("\n")
	return b.String()
}

// parseAnswer extracts the answer from the first well-formed "answer" tool call. An
// insufficient answer, a missing call, or a malformed one all report not-sufficient,
// which the gate blocks on — a derivation that did not cleanly answer has not
// answered.
func parseAnswer(comp modeldriver.Completion) (any, bool, error) {
	for _, call := range comp.ToolCalls {
		if call.Name != answerTool.Name {
			continue
		}
		var out struct {
			Sufficient bool            `json:"sufficient"`
			Answer     json.RawMessage `json:"answer"`
		}
		if err := json.Unmarshal(call.Input, &out); err != nil {
			return nil, false, nil
		}
		if !out.Sufficient || len(out.Answer) == 0 {
			return nil, false, nil
		}
		var value any
		if err := json.Unmarshal(out.Answer, &value); err != nil {
			return nil, false, nil
		}
		return value, true, nil
	}
	return nil, false, nil
}
