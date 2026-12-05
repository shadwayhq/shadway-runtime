package anthropic_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// planBody runs one Plan and returns the request body's top-level fields.
func planBody(t *testing.T, req modeldriver.Request) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Errorf("request body: %v", err)
		}
		if strings.Contains(string(raw), "budget_tokens") {
			t.Errorf("request carries budget_tokens: %s", raw)
		}
		io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
	})
	if _, err := d.Plan(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	return fields
}

// TestPlanAdaptsToModelFamily pins the request surface per family: effort as
// output_config.effort, thinking disabled only where the model allows it, no
// temperature where only the default is accepted, no forced tool choice where
// it is rejected (Haiku 5.5 accepts it; Opus and Sonnet 5.5 do not), and
// older models unchanged.
func TestPlanAdaptsToModelFamily(t *testing.T) {
	temperature := 0.0
	tools := []modeldriver.Tool{{Name: "answer"}}
	cases := []struct {
		name         string
		model        string
		effort       string
		wantThinking string
		wantOutput   string
		wantTemp     string
		wantChoice   string
	}{
		{name: "haiku 5.5 default effort", model: "claude-haiku-5-5", wantChoice: `{"type":"any"}`},
		{name: "haiku 5.5 low", model: "claude-haiku-5-5", effort: "low", wantOutput: `{"effort":"low"}`, wantChoice: `{"type":"any"}`},
		{name: "haiku 5.5 none disables thinking", model: "claude-haiku-5-5", effort: "none", wantThinking: `{"type":"disabled"}`, wantChoice: `{"type":"any"}`},
		{name: "haiku 5.5 minimal", model: "claude-haiku-5-5", effort: "minimal", wantOutput: `{"effort":"low"}`, wantChoice: `{"type":"any"}`},
		{name: "opus 5.5 none is low effort", model: "claude-opus-5-5", effort: "none", wantOutput: `{"effort":"low"}`},
		{name: "sonnet 5.5 max", model: "claude-sonnet-5-5", effort: "max", wantOutput: `{"effort":"max"}`},
		{name: "haiku 4.5 unchanged", model: "claude-haiku-4-5", effort: "low", wantTemp: "0", wantChoice: `{"type":"any"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := planBody(t, modeldriver.Request{
				Model: tc.model, ReasoningEffort: tc.effort, Temperature: &temperature,
				Tools: tools, RequireTool: true,
				Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "q"}},
			})
			for _, f := range []struct{ key, want string }{
				{key: "thinking", want: tc.wantThinking},
				{key: "output_config", want: tc.wantOutput},
				{key: "temperature", want: tc.wantTemp},
				{key: "tool_choice", want: tc.wantChoice},
			} {
				if got := string(fields[f.key]); got != f.want {
					t.Errorf("%s = %q, want %q", f.key, got, f.want)
				}
			}
		})
	}
}

func TestPlanRefusesPrefillOnModelsThatRejectIt(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a prefill reached the API")
	})
	_, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "claude-haiku-5-5",
		Messages: []modeldriver.Message{
			{Role: modeldriver.RoleUser, Content: "q"},
			{Role: modeldriver.RoleAssistant, Content: "{"},
		},
	})
	if modeldriver.ClassOf(err) != modeldriver.ClassInvalidRequest {
		t.Fatalf("error = %v, want an invalid request", err)
	}
}
