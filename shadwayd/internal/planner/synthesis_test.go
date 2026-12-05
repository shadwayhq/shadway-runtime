package planner_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func newSynthesizer(t *testing.T, d modeldriver.Driver) *planner.Synthesizer {
	t.Helper()
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", d)
	s, err := planner.NewSynthesizer(reg, stubModelSource{model: "anthropic/claude-test"}, planner.ResolverConfig{})
	if err != nil {
		t.Fatalf("NewSynthesizer: %v", err)
	}
	return s
}

// TestSynthesisMintsIdsAndLinksSpans proves the synthesizer mints real asr_/iss_
// ids, links each span to its assertion by the minted id (not the model's
// handle), resolves an assertion's issue handle to the issue opened this round,
// and never lets the model set a status.
func TestSynthesisMintsIdsAndLinksSpans(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "open_issue", Input: json.RawMessage(`{"id":"q1","question":"Do I owe the money?","class":"contractual_term"}`)},
			{Name: "assert", Input: json.RawMessage(`{"id":"a1","statement":"No express repayment clause","class":"contractual_term","issue":"q1","supports":[{"artifact_id":"art_agreement","page":2,"excerpt":"no repayment is required"}]}`)},
			{Name: "resolved", Input: json.RawMessage(`{"verdict":"sufficient"}`)},
		},
	}}
	syn, err := newSynthesizer(t, d).Synthesize(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	if len(syn.Issues) != 1 || !strings.HasPrefix(syn.Issues[0].ID, "iss_") || syn.Issues[0].State != agent.IssueOpen {
		t.Fatalf("issues = %+v, want one open iss_ issue", syn.Issues)
	}
	if len(syn.Assertions) != 1 {
		t.Fatalf("assertions = %+v, want 1", syn.Assertions)
	}
	a := syn.Assertions[0]
	if !strings.HasPrefix(a.ID, "asr_") {
		t.Fatalf("assertion id = %q, want a minted asr_ id", a.ID)
	}
	// The model's handle "a1" must not survive, and the issue handle "q1" must
	// resolve to the issue minted this round.
	if a.ID == "a1" || a.IssueID != syn.Issues[0].ID {
		t.Fatalf("assertion id/issue = %q/%q, want minted id linked to %q", a.ID, a.IssueID, syn.Issues[0].ID)
	}
	if a.Status != "" {
		t.Fatalf("assertion status = %q, the model must not set one", a.Status)
	}
	if a.Kind != agent.AssertedByModel {
		t.Fatalf("assertion kind = %q, want model default", a.Kind)
	}
	if len(syn.EvidenceSpans) != 1 {
		t.Fatalf("spans = %+v, want 1", syn.EvidenceSpans)
	}
	sp := syn.EvidenceSpans[0]
	if sp.AssertionID != a.ID || sp.ArtifactID != "art_agreement" || sp.Role != agent.EvidenceSupports {
		t.Fatalf("span = %+v, want linked to the minted assertion", sp)
	}
	if sp.Locator.Page == nil || *sp.Locator.Page != 2 {
		t.Fatalf("span locator page = %v, want 2", sp.Locator.Page)
	}
	if syn.Verdict != agent.VerdictSufficient {
		t.Fatalf("verdict = %q, want sufficient", syn.Verdict)
	}
}

// TestSynthesisSkipsUnknownClass proves an assertion with a class outside the
// claim taxonomy is dropped — the model cannot invent a class the status
// computation does not understand.
func TestSynthesisSkipsUnknownClass(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls: []modeldriver.ToolCall{
			{Name: "assert", Input: json.RawMessage(`{"id":"a1","statement":"nonsense","class":"vibes"}`)},
		},
	}}
	syn, err := newSynthesizer(t, d).Synthesize(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(syn.Assertions) != 0 {
		t.Fatalf("assertions = %+v, want none (unknown class dropped)", syn.Assertions)
	}
}

// TestSynthesisTruncatedIsNotApplied proves a truncated synthesis comes back
// empty and flagged, so the resolver does not apply a half-written proposal.
func TestSynthesisTruncatedIsNotApplied(t *testing.T) {
	d := &captureDriver{out: modeldriver.Completion{StopReason: modeldriver.StopMaxTokens}}
	syn, err := newSynthesizer(t, d).Synthesize(context.Background(), researchPrompt())
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !syn.Truncated || len(syn.Assertions) != 0 {
		t.Fatalf("truncated synthesis should be empty, got %+v", syn)
	}
}
