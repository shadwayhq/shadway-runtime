// Package verifier is shadwayd's model-backed [agent.Verifier]: the adversarial
// check a high-consequence action clears before it executes. The gateway has
// already ruled the action authorized and the deterministic sufficiency and
// numeric checks have already passed; the verifier makes the judgment those
// cannot — does the drafted action actually follow from the evidence it cites,
// or does it overreach?
//
// It narrows only. A verdict can turn an Allow into a block or an escalate; it
// can never widen a denial. The requirements layer that calls it enforces that
// invariant — the verifier just rules. A call that cannot produce a usable
// verdict (a truncated response, no rule tool call) fails closed to a block: a
// check that did not run is not a check that passed.
//
// One model call per Verify, mirroring the planner: each verification is its own
// step, its own journaled result, and its own line of inference cost, carried on
// the returned [shadway.Verification] so the ledger records what the verifier saw
// and what it charged.
package verifier

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// DefaultMaxTokens bounds a verification response when Config leaves it zero. A
// verdict plus one sentence of reason is small; the budget is generous enough for
// a reasoning model to think first without inviting an essay.
const DefaultMaxTokens = 2048

// ModelSource resolves which model verifies a task's actions. It is a port, not
// a fixed model id, so a mandate verifies against a model chosen for it — today
// the task's own agent model, backed by the store; a dedicated verifier model
// later — without the verifier knowing how that choice is made.
type ModelSource interface {
	// ModelFor returns the provider-qualified model id ("anthropic/claude-...")
	// that should verify actions for this task.
	ModelFor(ctx context.Context, taskID string) (string, error)
}

// Config tunes the verifier.
type Config struct {
	// MaxTokens caps each verification response; <= 0 uses DefaultMaxTokens.
	MaxTokens int
}

// Verifier is the model-backed adversarial action check. Construct it with [New];
// it is safe for concurrent use.
type Verifier struct {
	registry *modeldriver.Registry
	models   ModelSource
	cfg      Config
}

var _ agent.Verifier = (*Verifier)(nil)

// New builds a verifier over a driver registry and a model source. Both are
// required.
func New(registry *modeldriver.Registry, models ModelSource, cfg Config) (*Verifier, error) {
	if registry == nil {
		return nil, fmt.Errorf("verifier: driver registry is required")
	}
	if models == nil {
		return nil, fmt.Errorf("verifier: model source is required")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	return &Verifier{registry: registry, models: models, cfg: cfg}, nil
}

// Verify satisfies [agent.Verifier]. It resolves the task's model, makes exactly
// one model call, and turns the completion into a verdict. An infrastructure
// failure (no model, a driver error) returns an error, which the requirements
// layer treats as a block. A completion that returns no usable verdict is not an
// error but a fail-closed block, carried with the call's usage so the audit shows
// the verifier ran and what it cost.
func (v *Verifier) Verify(ctx context.Context, in agent.VerifierInput) (shadway.Verification, error) {
	model, err := v.models.ModelFor(ctx, in.Task.ID)
	if err != nil {
		return shadway.Verification{}, fmt.Errorf("verifier: resolve model: %w", err)
	}
	driver, vendorModel, err := v.registry.Resolve(model)
	if err != nil {
		return shadway.Verification{}, fmt.Errorf("verifier: %w", err)
	}

	req := modeldriver.Request{
		Model:     vendorModel,
		System:    systemPrompt,
		Messages:  []modeldriver.Message{{Role: modeldriver.RoleUser, Content: renderInput(in)}},
		Tools:     []modeldriver.Tool{ruleTool},
		MaxTokens: v.cfg.MaxTokens,
		SessionID: in.Task.ID,
	}
	// A verification is the task's compute just as a plan is, admitted under the
	// same per-org rate. Attempt is zero: the verifier makes one call and rules
	// block rather than retrying, so there is no second physical call to charge.
	admitCtx := admission.WithIdentity(ctx, admission.Identity{
		OrgID: in.Task.OrgID, Mode: in.Task.Mode, OperationID: in.OperationID,
	})
	started := time.Now()
	comp, err := driver.Plan(admitCtx, req)
	if err != nil {
		return shadway.Verification{}, fmt.Errorf("verifier: model call: %w", err)
	}
	usage := v.usageOf(model, vendorModel, comp, time.Since(started))

	// A response cut off at the budget may have started a verdict it never
	// finished. Do not read a partial ruling; fail closed and let the audit show
	// the truncation.
	if comp.StopReason == modeldriver.StopMaxTokens {
		usage.Truncated = true
		return shadway.Verification{Verdict: shadway.VerifyBlock, Reason: "truncated", Inference: usage}, nil
	}

	verdict, reason, ok := parseRule(comp)
	if !ok {
		return shadway.Verification{Verdict: shadway.VerifyBlock, Reason: "no_verdict", Inference: usage}, nil
	}
	return shadway.Verification{Verdict: verdict, Reason: reason, Inference: usage}, nil
}

// usageOf renders the driver's account of the call into the runtime's inference
// record, stamped with the verification purpose so the ledger and meter can tell
// a verifier call apart from a planner call. Attempt is always zero: the verifier
// makes one call and does not retry on truncation — it rules block instead.
func (v *Verifier) usageOf(requested, vendorModel string, comp modeldriver.Completion, latency time.Duration) *shadway.InferenceUsage {
	completedAt := time.Now().UTC()
	usage := &shadway.InferenceUsage{
		MeteringVersion: 1, CompletedAt: &completedAt,
		CredentialOwner: comp.Owner(), UsageReported: comp.Usage != nil,
		Purpose:        shadway.InferenceVerification,
		RequestedModel: requested,
		Model:          comp.Model,
		Provider:       comp.Provider,
		RequestID:      comp.RequestID,
		MaxTokens:      v.cfg.MaxTokens,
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
