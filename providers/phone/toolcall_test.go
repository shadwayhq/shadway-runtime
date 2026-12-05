package phone

import (
	"strings"
	"testing"
)

// TestParseCommitCallFromRetellsPayload parses a commit in the shape Retell
// actually sends: name, call and args, with no top-level tool_call_id. The id
// comes from the call's transcript, so the commit reaches the gate instead of
// being refused as malformed.
func TestParseCommitCallFromRetellsPayload(t *testing.T) {
	body := []byte(`{
      "name": "shadway_commit",
      "call": {
        "call_id": "call_abc",
        "metadata": {"shadway_operation_id": "op_1"},
        "transcript_with_tool_calls": [
          {"role": "agent", "content": "What time works?"},
          {"role": "tool_call_invocation", "tool_call_id": "tc_9", "name": "shadway_commit",
           "arguments": "{\"summary\": \"follow-up call at 5 PM\", \"kind\": \"appointment\"}"}
        ]
      },
      "args": {"kind": "appointment", "summary": "follow-up call at 5 PM"}
    }`)
	call, err := ParseCommitCall(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if call.ToolCallID != "tc_9" || call.OperationID != "op_1" {
		t.Fatalf("ids = %q / %q, want tc_9 / op_1", call.ToolCallID, call.OperationID)
	}
}

// TestToolCallIDWithoutTranscript derives a stable id when the transcript has
// no matching invocation: a redelivery gets the same id, different arguments
// get a different one.
func TestToolCallIDWithoutTranscript(t *testing.T) {
	a := toolCallID([]byte(`{"name":"shadway_action","call":{"call_id":"c1"},"args":{"action":"x","params":{"a":1,"b":2}}}`))
	again := toolCallID([]byte(`{"name":"shadway_action","call":{"call_id":"c1"},"args":{"params":{"b":2,"a":1},"action":"x"}}`))
	other := toolCallID([]byte(`{"name":"shadway_action","call":{"call_id":"c1"},"args":{"action":"y"}}`))
	if !strings.HasPrefix(a, "derived_") || a != again || a == other {
		t.Fatalf("ids = %q, %q, %q; want one stable derived id per distinct call", a, again, other)
	}
	if toolCallID([]byte(`{"name":"shadway_action","call":{},"args":{}}`)) != "" {
		t.Fatal("a call with no call id should get no tool call id")
	}
}
