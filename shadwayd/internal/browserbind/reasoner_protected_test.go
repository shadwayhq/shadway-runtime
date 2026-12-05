package browserbind

import (
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestProtectedToolsOnlyAppearForAllowlistedRuns(t *testing.T) {
	names := func(tools []modeldriver.Tool) []string {
		out := make([]string, len(tools))
		for i := range tools {
			out[i] = tools[i].Name
		}
		return out
	}
	if slices.Contains(names(toolsFor(nil)), "propose_protected_fill") {
		t.Fatal("protected tool exposed without protected aliases")
	}
	got := names(toolsFor([]string{"protected.email"}))
	if !slices.Contains(got, "propose_protected_fill") || !slices.Contains(got, "propose_protected_upload") {
		t.Fatalf("protected tools missing from allowlisted run: %v", got)
	}
}

func TestParseProtectedProposal(t *testing.T) {
	dec, err := parseDecision(modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{{
		Name:  "propose_protected_fill",
		Input: []byte(`{"alias":"protected.email","element_handle":"field-7","semantic":"email"}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if dec.kind != decisionProtectedFill || dec.alias != "protected.email" || dec.element != "field-7" || dec.semantic != "email" {
		t.Fatalf("decision = %+v", dec)
	}

	bad, err := parseDecision(modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{{
		Name: "propose_protected_upload", Input: []byte(`{"alias":"protected.file"}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if bad.kind != decisionProtocol {
		t.Fatalf("incomplete upload = %+v, want protocol violation", bad)
	}
}

func TestParseProtectedProposalBoundsArguments(t *testing.T) {
	tooLong := make([]byte, 513)
	for i := range tooLong {
		tooLong[i] = 'x'
	}
	dec, err := parseDecision(modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{{
		Name:  "propose_protected_fill",
		Input: []byte(`{"alias":"protected.email","element_handle":"` + string(tooLong) + `","semantic":"email"}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if dec.kind != decisionProtocol {
		t.Fatalf("oversized proposal = %+v, want protocol violation", dec)
	}
}
