package phone

import "testing"

// TestParseCommitCall proves a well-formed custom-function request decodes its call
// id, the operation id from metadata, the tool-call id, and the commitment args.
func TestParseCommitCall(t *testing.T) {
	body := []byte(`{
      "call": {"call_id": "call_abc", "metadata": {"shadway_operation_id": "exec:t:0:0"}},
      "name": "shadway_commit",
      "tool_call_id": "tool_1",
      "args": {"kind": "enroll", "summary": "enroll in the plan", "amount_minor": 2500, "effective_date": "2026-09-01"}
    }`)
	call, err := ParseCommitCall(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if call.CallID != "call_abc" || call.OperationID != "exec:t:0:0" || call.ToolCallID != "tool_1" {
		t.Fatalf("ids = %+v, want call_abc / exec:t:0:0 / tool_1", call)
	}
	if call.Kind != "enroll" || call.AmountMinor != 2500 {
		t.Fatalf("args = %q/%d, want enroll/2500", call.Kind, call.AmountMinor)
	}
}

// TestParseCommitCallRejectsWrongFunction proves the gate refuses any function other
// than the commitment gate, so the endpoint governs exactly one surface.
func TestParseCommitCallRejectsWrongFunction(t *testing.T) {
	body := []byte(`{"call":{"call_id":"c"},"name":"lookup_balance","tool_call_id":"t","args":{}}`)
	if _, err := ParseCommitCall(body); err == nil {
		t.Fatalf("parse accepted a non-commit function, want an error")
	}
}

// TestParseCommitCallRequiresIDs proves a request missing the call id or tool-call
// id is rejected, since the gate can neither correlate nor stay idempotent without them.
func TestParseCommitCallRequiresIDs(t *testing.T) {
	body := []byte(`{"call":{"call_id":""},"name":"shadway_commit","tool_call_id":"","args":{}}`)
	if _, err := ParseCommitCall(body); err == nil {
		t.Fatalf("parse accepted a request with no ids, want an error")
	}
}

// TestEncodeCommitResponse proves the verdict renders as the function-result body.
func TestEncodeCommitResponse(t *testing.T) {
	raw, err := EncodeCommitResponse(CommitResponse{Result: "declined", Say: "not on this call"})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := `{"result":"declined","say":"not on this call"}`
	if string(raw) != want {
		t.Fatalf("encoded = %s, want %s", raw, want)
	}
}
