package planner

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// DefaultResolverMaxTokens bounds a resolver pass's output. A plan or synthesis
// is a compact set of tool calls, not prose, so this is smaller than the
// planner's ceiling; a pass that truncates against it is treated as unusable and
// the resolver stops the round rather than acting on a half-written proposal.
const DefaultResolverMaxTokens = 4096

// ModelSource resolves the model a task plans against. The resolver passes reuse
// the task's pinned planner model rather than carrying their own, so a mandate's
// choice of model governs its research too.
type ModelSource interface {
	ModelFor(ctx context.Context, taskID string) (string, error)
}

// ResolverConfig bounds a resolver pass's model call.
type ResolverConfig struct {
	MaxTokens int
}

// ResearchPlanner is the resolver's first model pass. It reads the case brief
// and the routed sources and proposes which staged candidates to fetch and which
// searches to run. It proposes only: the runtime validates every request against
// what is staged and routed and rules each through the retrieval gateway, so a
// search the model names against an ungranted instance never runs.
type ResearchPlanner struct {
	registry *modeldriver.Registry
	models   ModelSource
	cfg      ResolverConfig
}

var _ agent.ResearchPlanner = (*ResearchPlanner)(nil)

// NewResearchPlanner binds the pass to the driver registry and the model source.
func NewResearchPlanner(registry *modeldriver.Registry, models ModelSource, cfg ResolverConfig) (*ResearchPlanner, error) {
	if registry == nil {
		return nil, fmt.Errorf("planner: driver registry is required")
	}
	if models == nil {
		return nil, fmt.Errorf("planner: model source is required")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultResolverMaxTokens
	}
	return &ResearchPlanner{registry: registry, models: models, cfg: cfg}, nil
}

// Plan implements agent.ResearchPlanner.
func (p *ResearchPlanner) Plan(ctx context.Context, prompt shadway.Prompt) (agent.ResearchPlan, error) {
	driver, vendorModel, model, err := resolveModel(ctx, p.registry, p.models, prompt)
	if err != nil {
		return agent.ResearchPlan{}, err
	}
	req := modeldriver.Request{
		Model:     vendorModel,
		System:    prompt.System,
		Messages:  toMessages(prompt.Messages),
		Tools:     researchTools,
		MaxTokens: p.cfg.MaxTokens,
		SessionID: prompt.Meta[MetaSessionID],
	}
	started := time.Now()
	comp, err := driver.Plan(admitCompute(ctx, prompt, shadway.InferenceResearchPlan), req)
	if err != nil {
		return agent.ResearchPlan{}, fmt.Errorf("planner: research plan call: %w", inferenceError(model, err))
	}
	usage := resolverUsage(shadway.InferenceResearchPlan, model, vendorModel, p.cfg.MaxTokens, comp, time.Since(started))
	if comp.StopReason == modeldriver.StopMaxTokens {
		usage.Truncated = true
		return agent.ResearchPlan{Truncated: true, Inference: usage}, nil
	}
	plan := parseResearchPlan(comp)
	plan.Inference = usage
	return plan, nil
}

// researchTools is the resolver's first-pass vocabulary: name a search against a
// routed instance, name a staged candidate to fetch, or open a need the case
// still has. done is offered so a model that has nothing to propose can say so;
// the runtime parses every call regardless.
var researchTools = []modeldriver.Tool{
	{
		Name:        "search",
		Description: "Search one granted source instance for candidates. Names an instance the router selected for a current need; the runtime denies any other.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "source_instance_id": {"type": "string", "description": "Id (src_...) of the instance to search."},
    "query": {"type": "string", "description": "The search query."},
    "domains": {"type": "array", "items": {"type": "string"}, "description": "Information domains the query targets."},
    "limit": {"type": "integer", "description": "Maximum candidates to return."}
  },
  "required": ["source_instance_id", "query"]
}`),
	},
	{
		Name:        "fetch",
		Description: "Fetch a candidate a prior round's search staged, turning it into an artifact. A candidate is a name, not a right; only a staged one may be fetched.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "source_instance_id": {"type": "string", "description": "Id (src_...) of the candidate's source instance."},
    "external_id": {"type": "string", "description": "The candidate's external id within that instance."},
    "version": {"type": "string", "description": "The candidate's version, if it has one."}
  },
  "required": ["source_instance_id", "external_id"]
}`),
	},
	{
		Name:        "open_need",
		Description: "Record a question the case still needs answered, to route to a source in a later round.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "question": {"type": "string"},
    "issue_id": {"type": "string", "description": "Id (iss_...) of the issue this need bears on, if any."},
    "required_classes": {"type": "array", "items": {"type": "string"}, "description": "Source classes that could settle it (e.g. signed_agreement)."},
    "domains": {"type": "array", "items": {"type": "string"}},
    "disconfirming": {"type": "boolean", "description": "True when the need is to actively look for evidence AGAINST the current belief."}
  },
  "required": ["question"]
}`),
	},
	{
		Name:        "done",
		Description: "Signal there is nothing to fetch, search, or open this round.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}}`),
	},
}

// parseResearchPlan turns a completion's tool calls into a research plan. Every
// call is read (a plan legitimately fans out several searches and fetches at
// once); a call whose arguments do not decode is skipped rather than failing the
// whole pass, so one malformed call cannot sink a round's worth of good ones.
func parseResearchPlan(comp modeldriver.Completion) agent.ResearchPlan {
	var plan agent.ResearchPlan
	for _, call := range comp.ToolCalls {
		switch call.Name {
		case "search":
			var in struct {
				SourceInstanceID string   `json:"source_instance_id"`
				Query            string   `json:"query"`
				Domains          []string `json:"domains"`
				Limit            int      `json:"limit"`
			}
			if json.Unmarshal(call.Input, &in) != nil || in.SourceInstanceID == "" {
				continue
			}
			plan.Searches = append(plan.Searches, agent.PlannedSearch{
				SourceInstanceID: in.SourceInstanceID,
				Request: source.SearchRequest{
					Query:   in.Query,
					Domains: informationDomains(in.Domains),
					Limit:   in.Limit,
				},
			})
		case "fetch":
			var in struct {
				SourceInstanceID string `json:"source_instance_id"`
				ExternalID       string `json:"external_id"`
				Version          string `json:"version"`
			}
			if json.Unmarshal(call.Input, &in) != nil || in.SourceInstanceID == "" || in.ExternalID == "" {
				continue
			}
			plan.Fetches = append(plan.Fetches, source.Ref{
				SourceInstanceID: in.SourceInstanceID, ExternalID: in.ExternalID, Version: in.Version,
			})
		case "open_need":
			var in struct {
				Question        string   `json:"question"`
				IssueID         string   `json:"issue_id"`
				RequiredClasses []string `json:"required_classes"`
				Domains         []string `json:"domains"`
				Disconfirming   bool     `json:"disconfirming"`
			}
			if json.Unmarshal(call.Input, &in) != nil || in.Question == "" {
				continue
			}
			plan.Needs = append(plan.Needs, agent.InformationNeed{
				ID:              ids.New("ned"),
				Question:        in.Question,
				IssueID:         in.IssueID,
				RequiredClasses: sourceClasses(in.RequiredClasses),
				Domains:         informationDomains(in.Domains),
				Disconfirming:   in.Disconfirming,
				Status:          agent.NeedOpen,
			})
		}
	}
	return plan
}
