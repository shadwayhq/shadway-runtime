package runtimeadapt

import (
	"fmt"
	"sort"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
)

// Compiler is the runtime's agent.ContextCompiler. It assembles the prompt with
// one of the SDK's compilers (the working-set compiler by default), then stamps the task id into the prompt's
// metadata so the planner's ToolSource can resolve this task's model and tools.
//
// The tools a task may propose are a per-mandate fact (its pinned capability
// revisions), but the prompt the loop builds does not carry the task id anywhere a
// pure ToolSource could read it — the compiler is the one place that holds the task.
// Stamping it here is what lets a single planner serve every task without knowing
// any of them in advance. Compile stays pure (it only reads its arguments and sets a
// map entry), so the loop's determinism contract is preserved.
type Compiler struct {
	inner agent.ContextCompiler
}

var _ agent.ContextCompiler = (*Compiler)(nil)

// Context compiler names, the values of SHADWAYD_CONTEXT_COMPILER.
const (
	// CompilerWorkingSet renders the runtime-owned working set with a stable,
	// cacheable prefix. It is the default.
	CompilerWorkingSet = "working_set"
	// CompilerTranscript is the SDK's DefaultCompiler: semantic state plus a
	// 64-step transcript. It stays available to roll back to.
	CompilerTranscript = "transcript"
)

// NewCompiler wraps the SDK's WorkingSetCompiler with task-id stamping.
func NewCompiler() *Compiler {
	return &Compiler{inner: agent.WorkingSetCompiler{}}
}

// NewCompilerNamed wraps the named compiler; an unknown name is an error so a
// typo in configuration fails the boot rather than silently changing prompts.
func NewCompilerNamed(name string) (*Compiler, error) {
	switch name {
	case "", CompilerWorkingSet:
		return NewCompiler(), nil
	case CompilerTranscript:
		return &Compiler{inner: agent.DefaultCompiler{}}, nil
	default:
		return nil, fmt.Errorf("runtimeadapt: unknown context compiler %q", name)
	}
}

// Compile implements agent.ContextCompiler.
func (c *Compiler) Compile(task agent.Task, st agent.State, trigger agent.Trigger) (shadway.Prompt, error) {
	prompt, err := c.inner.Compile(task, st, trigger)
	if err != nil {
		return shadway.Prompt{}, err
	}
	if prompt.Meta == nil {
		prompt.Meta = make(map[string]string, 2)
	}
	prompt.Meta[planner.MetaTaskID] = task.ID
	// The task id is also the model session. Under the working-set compiler
	// every wake of a run shares the same system prompt, tool set, and task
	// contract, so a routing vendor keeping the run on one endpoint and prompt
	// cache reuses that prefix; the transcript compiler varies its system
	// prompt per wake and caches far less.
	prompt.Meta[planner.MetaSessionID] = task.ID
	// The confidentiality boundary of this inference: the join of the labelled
	// evidence, candidates, and assertions the compiler put in front of the
	// model. The planner stamps it onto every action, and the ActionResolver
	// taints outward sends by it — so restricted context the model saw cannot
	// leave through an action, whatever the model wrote.
	prompt.Security = inferenceSecurityOf(st)
	return prompt, nil
}

// inferenceSecurityOf computes the prompt's confidentiality boundary from the
// staged material the model is shown. Only restricted content raises it:
// restricted evidence, a restricted candidate snippet, or an assertion whose
// own label is restricted marks the whole inference restricted and gathers the
// allowed readers. Anything less sensitive leaves the boundary public, so
// ordinary case context never taints a normal send.
func inferenceSecurityOf(st agent.State) shadway.InferenceSecurity {
	var readers []string
	restricted := false
	markClassification := func(c artifact.Classification, audience []string) {
		if c == artifact.ClassificationRestricted {
			restricted = true
			readers = append(readers, audience...)
		}
	}
	for _, e := range st.Staging.Evidence {
		markClassification(e.Security.Classification, e.Security.Audience)
	}
	for _, c := range st.Staging.Candidates {
		markClassification(c.Security.Classification, c.Security.Audience)
	}
	for _, a := range st.Staging.Assertions {
		if a.Security.Confidentiality == shadway.ConfidentialityRestricted {
			restricted = true
			readers = append(readers, a.Security.Readers...)
		}
	}
	if !restricted {
		return shadway.InferenceSecurity{}
	}
	return shadway.InferenceSecurity{Classification: artifact.ClassificationRestricted, Audience: sortedUnique(readers)}
}

func sortedUnique(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	sort.Strings(in)
	out := in[:1]
	for _, v := range in[1:] {
		if v != out[len(out)-1] {
			out = append(out, v)
		}
	}
	return out
}
