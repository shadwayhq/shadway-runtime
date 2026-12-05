package phone

import (
	"testing"
)

// TestParseRequestInputCall covers the request_input webhook shapes the gate must
// accept and reject: a well-formed request, the wrong function name, and requests
// missing the ids, question, or field the gate cannot proceed without.
func TestParseRequestInputCall(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
		want    RequestInputRequest
	}{
		{
			name: "well formed",
			body: `{"call":{"call_id":"call-1","metadata":{"shadway_operation_id":"op-1"}},"name":"shadway_request_input","tool_call_id":"tc-1","args":{"question":"What is your policy number?","field":{"name":"policy_number","label":"Policy number","kind":"text"},"expires_in_seconds":120}}`,
			want: RequestInputRequest{
				CallID: "call-1", OperationID: "op-1", ToolCallID: "tc-1",
				Name: "shadway_request_input", Question: "What is your policy number?",
				Field:            InputField{Name: "policy_number", Label: "Policy number", Kind: "text"},
				ExpiresInSeconds: 120,
			},
		},
		{
			name:    "wrong function",
			body:    `{"call":{"call_id":"call-1"},"name":"shadway_action","tool_call_id":"tc-1","args":{"question":"q","field":{"name":"x","kind":"text"}}}`,
			wantErr: true,
		},
		{
			name:    "missing question",
			body:    `{"call":{"call_id":"call-1"},"name":"shadway_request_input","tool_call_id":"tc-1","args":{"field":{"name":"x","kind":"text"}}}`,
			wantErr: true,
		},
		{
			name:    "field missing kind",
			body:    `{"call":{"call_id":"call-1"},"name":"shadway_request_input","tool_call_id":"tc-1","args":{"question":"q","field":{"name":"x"}}}`,
			wantErr: true,
		},
		{
			name:    "malformed json",
			body:    `{"call":`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseRequestInputCall([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseRequestInputCall(%q) = nil error, want error", tc.body)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRequestInputCall: %v", err)
			}
			if got.CallID != tc.want.CallID || got.OperationID != tc.want.OperationID ||
				got.ToolCallID != tc.want.ToolCallID || got.Question != tc.want.Question ||
				got.Field != tc.want.Field || got.ExpiresInSeconds != tc.want.ExpiresInSeconds {
				t.Fatalf("ParseRequestInputCall = %+v, want %+v", got, tc.want)
			}
		})
	}
}
