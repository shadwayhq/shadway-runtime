package verifier

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// systemPrompt casts the model as an adversary whose only job is to find a
// reason the action should NOT go out. The framing is deliberate: a verifier
// asked "is this fine?" rubber-stamps; a verifier asked "what is wrong with
// this?" catches the overreach the planner is blind to because it wrote it. The
// verifier judges grounding, never authority — the gateway already ruled on what
// the mandate allows, so the verifier must not second-guess that, only whether
// the drafted action actually follows from the evidence it cites.
const systemPrompt = `You are the last check before an autonomous agent sends a consequential action into the world. You are adversarial by design: your job is to find a concrete reason this action should NOT go out, not to approve it.

You are given the drafted action, what it is required to satisfy, and the grounded basis and evidence the agent cited. Judge only whether the action FOLLOWS FROM its evidence:

- Does every factual claim in the action trace to a cited assertion or evidence excerpt?
- Does it state any figure, amount, date, name, or commitment the evidence does not support?
- Does it overstate certainty the evidence does not carry, or assert as settled something the evidence leaves open?

Do NOT judge whether the agent is authorized to act, whether the tone is right, or whether a human would phrase it differently. Authority was already decided. You judge grounding alone.

Call the "rule" tool exactly once:
- "pass": every claim follows from the cited basis and evidence.
- "block": the action overreaches, misstates, or asserts something its evidence does not support. Name the specific claim.
- "escalate": you cannot tell from what you were given whether the action is grounded. A human should look.

When in doubt, do not pass. An unsupported claim that reaches a counterparty cannot be recalled.`

// ruleTool is the single tool the verifier offers. Forcing the verdict through a
// tool call rather than free prose gives a machine-checkable ruling and keeps the
// verifier from negotiating with itself in prose the loop would have to parse.
var ruleTool = modeldriver.Tool{
	Name:        "rule",
	Description: "Record your verdict on whether the action follows from its evidence.",
	InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "verdict": {"type": "string", "enum": ["pass", "block", "escalate"]},
    "reason": {"type": "string", "description": "One sentence naming the specific claim or gap. Required for block and escalate."}
  },
  "required": ["verdict"]
}`),
}

// renderInput lays out everything the verifier judges against as one plain-text
// message: the action, the requirements it must meet, and the basis and evidence
// it cited. It never includes credentials, ids the model could act on, or the
// mandate's authority — only the grounded material the verdict turns on.
func renderInput(in agent.VerifierInput) string {
	var b strings.Builder

	b.WriteString("# Action under review\n")
	fmt.Fprintf(&b, "Tool: %s\n", in.Action.Name)
	if in.Action.Effect != "" {
		fmt.Fprintf(&b, "Effect: %s\n", in.Action.Effect)
	}
	if len(in.Action.Audience) > 0 {
		fmt.Fprintf(&b, "Reaches: %s\n", strings.Join(in.Action.Audience, ", "))
	}
	if params := renderParams(in.Action.Params); params != "" {
		b.WriteString("Parameters:\n")
		b.WriteString(params)
		b.WriteString("\n")
	}

	b.WriteString("\n# What this action must satisfy\n")
	req := in.Requirements
	if req.MinBasis > 0 {
		fmt.Fprintf(&b, "At least %d supporting assertion(s), each %s or stronger.\n", req.MinBasis, req.MinStatus)
	} else {
		b.WriteString("No minimum basis is required, but any claim it makes must still be grounded.\n")
	}

	b.WriteString("\n# Cited basis\n")
	if len(in.Basis) == 0 {
		b.WriteString("The action cited no supporting assertions.\n")
	}
	for _, a := range in.Basis {
		fmt.Fprintf(&b, "- [%s | %s] %s\n", a.Status, a.Class, a.Statement)
	}

	b.WriteString("\n# Evidence on the record\n")
	if len(in.Evidence) == 0 {
		b.WriteString("No evidence excerpts were staged this wake.\n")
	}
	for _, e := range in.Evidence {
		title := e.Title
		if title == "" {
			title = e.SourceURI
		}
		fmt.Fprintf(&b, "- %s", title)
		if e.Excerpt != "" {
			fmt.Fprintf(&b, ": %q", e.Excerpt)
		}
		b.WriteString("\n")
	}

	return b.String()
}

// renderParams marshals the action's parameters as indented JSON — the drafted
// body, subject, amount, and recipients are exactly what the verifier judges, so
// they go in verbatim. A marshal failure yields an empty string rather than an
// error: the verifier still has the action name and cited basis to rule on, and
// failing the whole verification because a param would not serialize would be its
// own overreach.
func renderParams(params map[string]any) string {
	if len(params) == 0 {
		return ""
	}
	out, err := json.MarshalIndent(params, "", "  ")
	if err != nil {
		return ""
	}
	return string(out)
}
