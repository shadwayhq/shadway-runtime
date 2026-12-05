package openrouter_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// TestPlanOmitsParametersTheRouteLacks pins that a model OpenRouter lists
// without temperature or forced tool choice is sent neither, since
// require_parameters would leave it no endpoint, while other models keep
// both.
func TestPlanOmitsParametersTheRouteLacks(t *testing.T) {
	cases := []struct {
		model      string
		wantTemp   string
		wantChoice string
	}{
		{model: "anthropic/claude-haiku-5.5"},
		{model: "anthropic/claude-opus-5.5"},
		{model: "anthropic/claude-haiku-4.5", wantTemp: "0", wantChoice: `"required"`},
		{model: "deepseek/deepseek-v4.1-flash", wantTemp: "0", wantChoice: `"required"`},
	}
	temperature := 0.0
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			var fields map[string]json.RawMessage
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Errorf("request body: %v", err)
				}
				io.WriteString(w, emptyTurn)
			})
			if _, err := d.Plan(context.Background(), modeldriver.Request{
				Model: tc.model, Temperature: &temperature, RequireTool: true,
				Tools: []modeldriver.Tool{{Name: "answer"}}, Messages: oneMessage("q"),
			}); err != nil {
				t.Fatal(err)
			}
			if got := string(fields["temperature"]); got != tc.wantTemp {
				t.Errorf("temperature = %q, want %q", got, tc.wantTemp)
			}
			if got := string(fields["tool_choice"]); got != tc.wantChoice {
				t.Errorf("tool_choice = %q, want %q", got, tc.wantChoice)
			}
		})
	}
}
