package planner_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// stubModelSource resolves every task to one model.
type stubModelSource struct{ model string }

func (m stubModelSource) ModelFor(context.Context, string) (string, error) { return m.model, nil }

func newResearchPlanner(t *testing.T, d modeldriver.Driver) *planner.ResearchPlanner {
	t.Helper()
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", d)
	p, err := planner.NewResearchPlanner(reg, stubModelSource{model: "anthropic/claude-test"}, planner.ResolverConfig{})
	if err != nil {
		t.Fatalf("NewResearchPlanner: %v", err)
	}
	return p
}

func researchPrompt() shadway.Prompt {
	return shadway.Prompt{System: "resolve", Meta: map[string]string{planner.MetaTaskID: "task-1"}}
}

func TestResolverCallsHaveDistinctStableIdentities(t *testing.T) {
	prompt := researchPrompt()
	prompt.Meta[agent.MetaOrgID] = "org"
	prompt.Meta[agent.MetaMode] = "live"
	prompt.Meta["wake"] = "2"
	prompt.Meta["research_round"] = "3"

	d := &ctxDriver{}
	if _, err := newResearchPlanner(t, d).Plan(context.Background(), prompt); err != nil {
		t.Fatal(err)
	}
	researchID, ok := admission.IdentityFrom(d.seen)
	if !ok {
		t.Fatal("research call missing admission identity")
	}
	if researchID.OperationID != "inference:task-1:research_plan:2:3" {
		t.Fatalf("research identity = %+v", researchID)
	}

	synth := newSynthesizer(t, d)
	if _, err := synth.Synthesize(context.Background(), prompt); err != nil {
		t.Fatal(err)
	}
	synthesisID, ok := admission.IdentityFrom(d.seen)
	if !ok {
		t.Fatal("synthesis call missing admission identity")
	}
	if synthesisID.OperationID != "inference:task-1:research_synthesis:2:3" {
		t.Fatalf("synthesis identity = %+v", synthesisID)
	}
	if researchID.OperationID == synthesisID.OperationID {
		t.Fatal("distinct physical calls share an identity")
	}
}

// TestResearchPlanParsesSearchesFetchesNeeds proves the planner turns each tool
// call into the right proposal, fans out several at once, and mints a real need
// id the model never provides.
func TestResearchPlanParsesSearchesFetchesNeeds(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "search", Input: json.RawMessage(`{"source_instance_id":"src_web","query":"withdrawal policy","domains":["policy"],"limit":5}`)},
			{Name: "fetch", Input: json.RawMessage(`{"source_instance_id":"src_web","external_id":"doc-1"}`)},
			{Name: "open_need", Input: json.RawMessage(`{"question":"Is there a repayment clause?","disconfirming":true,"required_classes":["signed_agreement"]}`)},
			{Name: "done", Input: json.RawMessage(`{}`)},
		},
	}}
	plan, err := newResearchPlanner(t, d).Plan(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Searches) != 1 || plan.Searches[0].SourceInstanceID != "src_web" || plan.Searches[0].Request.Query != "withdrawal policy" {
		t.Fatalf("searches = %+v", plan.Searches)
	}
	if plan.Searches[0].Request.Limit != 5 || len(plan.Searches[0].Request.Domains) != 1 {
		t.Fatalf("search request = %+v", plan.Searches[0].Request)
	}
	if len(plan.Fetches) != 1 || plan.Fetches[0].ExternalID != "doc-1" {
		t.Fatalf("fetches = %+v", plan.Fetches)
	}
	if len(plan.Needs) != 1 || plan.Needs[0].Question == "" || !plan.Needs[0].Disconfirming {
		t.Fatalf("needs = %+v", plan.Needs)
	}
	// The runtime owns need ids; the model supplies only the question.
	if plan.Needs[0].ID == "" || plan.Needs[0].Status != agent.NeedOpen {
		t.Fatalf("need id/status = %q/%q", plan.Needs[0].ID, plan.Needs[0].Status)
	}
}

// TestResearchPlanTruncatedIsNotActedOn proves a plan that hit the token ceiling
// comes back marked truncated and empty, so the resolver stops the round.
func TestResearchPlanTruncatedIsNotActedOn(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopMaxTokens}}
	plan, err := newResearchPlanner(t, d).Plan(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if !plan.Truncated || len(plan.Searches) != 0 || len(plan.Fetches) != 0 {
		t.Fatalf("truncated plan should be empty, got %+v", plan)
	}
}

// TestResearchPlanSkipsMalformedCall proves one undecodable call is dropped
// without sinking the good calls in the same completion.
func TestResearchPlanSkipsMalformedCall(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "search", Input: json.RawMessage(`{"source_instance_id":`)}, // truncated JSON
			{Name: "fetch", Input: json.RawMessage(`{"source_instance_id":"src_web","external_id":"doc-2"}`)},
		},
	}}
	plan, err := newResearchPlanner(t, d).Plan(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Searches) != 0 || len(plan.Fetches) != 1 {
		t.Fatalf("plan = %+v, want the good fetch kept and the bad search dropped", plan)
	}
}
