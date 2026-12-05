package planner

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Synthesizer is the resolver's second model pass. Over the artifacts fetched
// this round it proposes assertions, the located spans that back or cut against
// them, issue updates, and a sufficiency verdict. It proposes the links only:
// the runtime mints every id, resolves each span to a real evidence row, and
// computes each assertion's status class-relative to that evidence. A status the
// model states is discarded — the writer decides it.
//
// The model addresses assertions and newly-opened issues by its own local
// handles; this pass mints the real asr_/iss_ ids and rewrites every reference
// to them, so a span always points at a stored assertion and a stored issue. The
// pass runs inside a durable step, so minting fresh ids here is replay-safe.
type Synthesizer struct {
	registry *modeldriver.Registry
	models   ModelSource
	cfg      ResolverConfig
}

var _ agent.Synthesizer = (*Synthesizer)(nil)

// NewSynthesizer binds the pass to the driver registry and the model source.
func NewSynthesizer(registry *modeldriver.Registry, models ModelSource, cfg ResolverConfig) (*Synthesizer, error) {
	if registry == nil {
		return nil, fmt.Errorf("planner: driver registry is required")
	}
	if models == nil {
		return nil, fmt.Errorf("planner: model source is required")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultResolverMaxTokens
	}
	return &Synthesizer{registry: registry, models: models, cfg: cfg}, nil
}

// Synthesize implements agent.Synthesizer.
func (s *Synthesizer) Synthesize(ctx context.Context, prompt shadway.Prompt) (agent.Synthesis, error) {
	driver, vendorModel, model, err := resolveModel(ctx, s.registry, s.models, prompt)
	if err != nil {
		return agent.Synthesis{}, err
	}
	req := modeldriver.Request{
		Model:     vendorModel,
		System:    prompt.System,
		Messages:  toMessages(prompt.Messages),
		Tools:     synthesisTools,
		MaxTokens: s.cfg.MaxTokens,
		SessionID: prompt.Meta[MetaSessionID],
	}
	started := time.Now()
	comp, err := driver.Plan(admitCompute(ctx, prompt, shadway.InferenceResearchSynthesis), req)
	if err != nil {
		return agent.Synthesis{}, fmt.Errorf("planner: synthesis call: %w", inferenceError(model, err))
	}
	usage := resolverUsage(shadway.InferenceResearchSynthesis, model, vendorModel, s.cfg.MaxTokens, comp, time.Since(started))
	if comp.StopReason == modeldriver.StopMaxTokens {
		usage.Truncated = true
		return agent.Synthesis{Truncated: true, Inference: usage}, nil
	}
	syn := parseSynthesis(comp)
	syn.Inference = usage
	return syn, nil
}

// synthesisCite is a located citation the model proposes on an assertion.
type synthesisCite struct {
	ArtifactID     string `json:"artifact_id"`
	Page           *int   `json:"page"`
	CharStart      int    `json:"char_start"`
	CharEnd        int    `json:"char_end"`
	WholeDocument  bool   `json:"whole_document"`
	Field          string `json:"field"`
	Excerpt        string `json:"excerpt"`
	CounterpartyID string `json:"counterparty_id"`
}

// synthesisTools is the second-pass vocabulary: open a question, update one, or
// assert a claim with the evidence for and against it. resolved carries the
// sufficiency verdict for the round.
var synthesisTools = []modeldriver.Tool{
	{
		Name:        "open_issue",
		Description: "Open a new question the case must answer. Address it later by the handle you give here.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {"type": "string", "description": "A short handle you choose (e.g. q1) to reference this issue from an assertion this round."},
    "question": {"type": "string"},
    "class": {"type": "string", "description": "The claim class the question is about."},
    "asked_of": {"type": "string", "description": "Id of the counterparty the question was put to, if any."}
  },
  "required": ["id", "question"]
}`),
	},
	{
		Name:        "update_issue",
		Description: "Advance an existing issue (one already in the case brief) to a new state.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {"type": "string", "description": "The existing issue id (iss_...)."},
    "question": {"type": "string", "description": "The issue's question, restated."},
    "state": {"type": "string", "enum": ["open", "awaiting_response", "response_received", "answered", "resolved", "moot"]},
    "asked_of": {"type": "string"}
  },
  "required": ["id", "question", "state"]
}`),
	},
	{
		Name:        "assert",
		Description: "Assert a claim and cite the located evidence that backs it or cuts against it. Do not state a status; the runtime computes it from the evidence.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "id": {"type": "string", "description": "A short handle you choose (e.g. a1) for this assertion."},
    "statement": {"type": "string"},
    "class": {"type": "string", "enum": ["contractual_term", "legal_requirement", "institution_policy", "account_state", "statement_by_party", "event_occurred", "user_circumstance", "internal_decision"]},
    "kind": {"type": "string", "enum": ["model", "counterparty", "human", "actor"], "description": "Who makes the claim; defaults to model."},
    "issue": {"type": "string", "description": "The issue this bears on: an existing iss_ id, or a handle you opened this round."},
    "supports": {"type": "array", "items": {"$ref": "#/$defs/cite"}},
    "contradicts": {"type": "array", "items": {"$ref": "#/$defs/cite"}}
  },
  "required": ["id", "statement", "class"],
  "$defs": {
    "cite": {
      "type": "object",
      "properties": {
        "artifact_id": {"type": "string"},
        "page": {"type": "integer"},
        "char_start": {"type": "integer"},
        "char_end": {"type": "integer"},
        "whole_document": {"type": "boolean"},
        "field": {"type": "string"},
        "excerpt": {"type": "string"},
        "counterparty_id": {"type": "string"}
      },
      "required": ["artifact_id"]
    }
  }
}`),
	},
	{
		Name:        "resolved",
		Description: "State whether the case has learned enough to stop resolving this wake.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "verdict": {"type": "string", "enum": ["sufficient", "insufficient"]},
    "gaps": {"type": "array", "items": {"type": "string"}, "description": "What is still missing when insufficient."}
  },
  "required": ["verdict"]
}`),
	},
}

// parseSynthesis turns a completion's tool calls into a synthesis, minting a
// real id for every assertion and newly-opened issue and rewriting the model's
// handles to those ids. It reads open_issue first so an assertion this round can
// reference an issue opened this round regardless of tool-call order. A call
// whose arguments do not decode, or whose class is not a known claim class, is
// skipped rather than sinking the round.
func parseSynthesis(comp modeldriver.Completion) agent.Synthesis {
	var syn agent.Synthesis

	// Pass one: mint ids for issues opened this round, so an assertion can link to
	// one by the model's handle no matter which call came first.
	issueID := make(map[string]string)
	for _, call := range comp.ToolCalls {
		if call.Name != "open_issue" {
			continue
		}
		var in struct {
			ID       string `json:"id"`
			Question string `json:"question"`
			Class    string `json:"class"`
			AskedOf  string `json:"asked_of"`
		}
		if json.Unmarshal(call.Input, &in) != nil || in.ID == "" || in.Question == "" {
			continue
		}
		id := ids.New("iss")
		issueID[in.ID] = id
		syn.Issues = append(syn.Issues, agent.Issue{
			ID: id, Question: in.Question, Class: agent.ClaimClass(in.Class),
			State: agent.IssueOpen, AskedOf: in.AskedOf,
		})
	}

	for _, call := range comp.ToolCalls {
		switch call.Name {
		case "update_issue":
			var in struct {
				ID       string `json:"id"`
				Question string `json:"question"`
				State    string `json:"state"`
				AskedOf  string `json:"asked_of"`
			}
			if json.Unmarshal(call.Input, &in) != nil || in.ID == "" || in.Question == "" {
				continue
			}
			state := agent.IssueState(in.State)
			if !state.Valid() {
				continue
			}
			syn.Issues = append(syn.Issues, agent.Issue{ID: in.ID, Question: in.Question, State: state, AskedOf: in.AskedOf})
		case "assert":
			var in struct {
				ID          string          `json:"id"`
				Statement   string          `json:"statement"`
				Class       string          `json:"class"`
				Kind        string          `json:"kind"`
				Issue       string          `json:"issue"`
				Supports    []synthesisCite `json:"supports"`
				Contradicts []synthesisCite `json:"contradicts"`
			}
			if json.Unmarshal(call.Input, &in) != nil || in.Statement == "" {
				continue
			}
			class := agent.ClaimClass(in.Class)
			if !class.Valid() {
				continue
			}
			asrID := ids.New("asr")
			syn.Assertions = append(syn.Assertions, agent.Assertion{
				ID: asrID, Statement: in.Statement, Class: class,
				Kind: assertionKind(in.Kind), IssueID: resolveIssue(in.Issue, issueID),
			})
			syn.EvidenceSpans = append(syn.EvidenceSpans, spansOf(asrID, in.Supports, agent.EvidenceSupports)...)
			syn.EvidenceSpans = append(syn.EvidenceSpans, spansOf(asrID, in.Contradicts, agent.EvidenceContradicts)...)
		case "resolved":
			var in struct {
				Verdict string   `json:"verdict"`
				Gaps    []string `json:"gaps"`
			}
			if json.Unmarshal(call.Input, &in) != nil {
				continue
			}
			if in.Verdict == string(agent.VerdictSufficient) {
				syn.Verdict = agent.VerdictSufficient
			} else {
				syn.Verdict = agent.VerdictInsufficient
			}
			syn.Gaps = in.Gaps
		}
	}
	return syn
}

// spansOf builds the evidence spans for one assertion's cites in a given role.
func spansOf(assertionID string, cites []synthesisCite, role agent.EvidenceRole) []agent.EvidenceSpan {
	if len(cites) == 0 {
		return nil
	}
	out := make([]agent.EvidenceSpan, 0, len(cites))
	for _, c := range cites {
		if c.ArtifactID == "" {
			continue
		}
		out = append(out, agent.EvidenceSpan{
			AssertionID: assertionID,
			ArtifactID:  c.ArtifactID,
			Locator: artifact.Locator{
				ArtifactID: c.ArtifactID, Page: c.Page, CharStart: c.CharStart, CharEnd: c.CharEnd,
				WholeDocument: c.WholeDocument, Field: c.Field,
			},
			Excerpt:        c.Excerpt,
			Role:           role,
			CounterpartyID: c.CounterpartyID,
		})
	}
	return out
}

// resolveIssue maps an assertion's issue reference to a real id: a handle opened
// this round resolves to its minted id; anything else is passed through as an
// existing iss_ id (the writer drops a link to an id it does not know).
func resolveIssue(ref string, opened map[string]string) string {
	if id, ok := opened[ref]; ok {
		return id
	}
	return ref
}

// assertionKind defaults an unspecified or unknown kind to model — the runtime
// authors most assertions, and a counterparty/human/actor claim is the exception
// the model names explicitly.
func assertionKind(kind string) agent.AssertionKind {
	k := agent.AssertionKind(kind)
	if k.Valid() {
		return k
	}
	return agent.AssertedByModel
}
