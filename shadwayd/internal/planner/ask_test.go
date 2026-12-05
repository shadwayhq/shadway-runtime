package planner

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestAskPersonRidesAlongsideTheTurn(t *testing.T) {
	comp := modeldriver.Completion{ToolCalls: []modeldriver.ToolCall{
		{Name: toolAskPerson, Input: json.RawMessage(`{"headline":"Book Oct 20?","choices":[{"label":"Offer Thursday","suggested":true},{"label":"Book Oct 20","warning":"3 days late"}],"allow_other":false,"due_in_hours":4}`)},
		{Name: toolWaitForEvent, Input: json.RawMessage(`{}`)},
		{Name: toolAskPerson, Input: json.RawMessage(`not json`)},
	}}
	plan, err := parseCompletion(comp)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Next.Kind != agent.DirectiveAwait {
		t.Fatalf("directive = %v, want the wait to stand", plan.Next.Kind)
	}
	if len(plan.Asks) != 2 {
		t.Fatalf("asks = %d, want both, the bad one to be refused later", len(plan.Asks))
	}
	q := plan.Asks[0]
	if q.Headline != "Book Oct 20?" || len(q.Choices) != 2 || !q.Choices[0].Suggested || q.Choices[1].Warning != "3 days late" {
		t.Fatalf("ask = %+v", q)
	}
	if !q.NoOther || q.DueIn != 4*time.Hour {
		t.Fatalf("ask = %+v, want own words off and a 4h deadline", q)
	}
	if err := plan.Asks[1].Normalize().Validate(); err == nil {
		t.Fatal("an undecodable ask must fail validation")
	}
}
