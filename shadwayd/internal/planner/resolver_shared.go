package planner

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// admitCompute attaches the tenant and operation identity a planner-family model
// call is admitted under, read from the prompt metadata the compilers stamp. It
// is set on the context immediately before the model call so the admission
// decorator wrapping the driver registry can charge the per-org compute rate;
// the driver itself stays unaware of it. Purpose, wake, and research round
// distinguish physical calls on the same task; Attempt distinguishes a retry.
func admitCompute(ctx context.Context, prompt shadway.Prompt, purpose shadway.InferencePurpose) context.Context {
	opID := ""
	if taskID, wake := prompt.Meta[MetaTaskID], prompt.Meta["wake"]; taskID != "" && wake != "" {
		opID = "inference:" + taskID + ":" + string(purpose) + ":" + wake
		if round := prompt.Meta["research_round"]; round != "" {
			opID += ":" + round
		}
	}
	return admission.WithIdentity(ctx, admission.Identity{
		OrgID:       prompt.Meta[agent.MetaOrgID],
		Mode:        prompt.Meta[agent.MetaMode],
		OperationID: opID,
		Attempt:     attemptOf(prompt),
	})
}

// resolveModel resolves the driver and vendor model id for a resolver pass from
// the task's pinned model. It returns the driver, the bare vendor id, and the
// qualified id (for inference accounting and error lifting).
func resolveModel(ctx context.Context, registry *modeldriver.Registry, models ModelSource, prompt shadway.Prompt) (modeldriver.Driver, string, string, error) {
	model, err := models.ModelFor(ctx, prompt.Meta[MetaTaskID])
	if err != nil {
		return nil, "", "", fmt.Errorf("planner: resolve model: %w", err)
	}
	driver, vendorModel, err := registry.Resolve(model)
	if err != nil {
		return nil, "", "", fmt.Errorf("planner: %w", err)
	}
	return driver, vendorModel, model, nil
}

// resolverUsage builds the inference-accounting record for one resolver pass,
// stamped with the pass's purpose (research_plan or research_synthesis).
func resolverUsage(purpose shadway.InferencePurpose, requested, vendorModel string, maxTokens int, comp modeldriver.Completion, latency time.Duration) *shadway.InferenceUsage {
	completedAt := time.Now().UTC()
	usage := &shadway.InferenceUsage{
		MeteringVersion: 1, CompletedAt: &completedAt,
		CredentialOwner: comp.Owner(), UsageReported: comp.Usage != nil,
		Purpose:        purpose,
		RequestedModel: requested,
		Model:          comp.Model,
		Provider:       comp.Provider,
		RequestID:      comp.RequestID,
		MaxTokens:      maxTokens,
		LatencyMillis:  latency.Milliseconds(),
		Text:           shadway.ClipProse(comp.Text),
		Reasoning:      shadway.ClipProse(comp.Reasoning),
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

// informationDomains converts the model's plain domain strings to the typed
// domain values the router and adapters read.
func informationDomains(in []string) []source.InformationDomain {
	if len(in) == 0 {
		return nil
	}
	out := make([]source.InformationDomain, len(in))
	for i, d := range in {
		out[i] = source.InformationDomain(d)
	}
	return out
}

// sourceClasses converts the model's plain class strings to the typed source
// classes a need's routing reads. An unknown string is kept as-is; the router
// treats a class no source can supply as simply unroutable, not an error.
func sourceClasses(in []string) []epistemic.SourceClass {
	if len(in) == 0 {
		return nil
	}
	out := make([]epistemic.SourceClass, len(in))
	for i, c := range in {
		out[i] = epistemic.SourceClass(c)
	}
	return out
}
