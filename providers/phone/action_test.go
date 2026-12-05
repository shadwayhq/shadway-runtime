package phone

import (
	"testing"
)

// TestParseActionCall covers the action webhook shapes the gate must accept and
// reject: a well-formed call, a call naming the wrong function, and calls missing
// the ids or action name the gate cannot proceed without.
func TestParseActionCall(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
		want    ActionRequest
	}{
		{
			name: "well formed",
			body: `{"call":{"call_id":"call-1","metadata":{"shadway_operation_id":"op-1"}},"name":"shadway_action","tool_call_id":"tc-1","args":{"action":"email.search","params":{"query":"invoice"}}}`,
			want: ActionRequest{
				CallID: "call-1", OperationID: "op-1", ToolCallID: "tc-1",
				Name: "shadway_action", ActionName: "email.search",
				Params: []byte(`{"query":"invoice"}`),
			},
		},
		{
			name:    "wrong function",
			body:    `{"call":{"call_id":"call-1"},"name":"shadway_commit","tool_call_id":"tc-1","args":{"action":"email.search"}}`,
			wantErr: true,
		},
		{
			name:    "missing action",
			body:    `{"call":{"call_id":"call-1"},"name":"shadway_action","tool_call_id":"tc-1","args":{}}`,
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
			got, err := ParseActionCall([]byte(tc.body))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseActionCall(%q) = nil error, want error", tc.body)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseActionCall: %v", err)
			}
			if got.CallID != tc.want.CallID || got.OperationID != tc.want.OperationID ||
				got.ToolCallID != tc.want.ToolCallID || got.ActionName != tc.want.ActionName {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			if string(got.Params) != string(tc.want.Params) {
				t.Fatalf("params = %s, want %s", got.Params, tc.want.Params)
			}
			if got.ParamsDigest == "" {
				t.Fatal("params digest is empty")
			}
		})
	}
}

// TestParseActionCallDigestStable proves the digest depends on the params' meaning,
// not their byte form: two deliveries that differ only in key order and whitespace
// digest identically, so a retried tool call dedupes; a genuinely different payload
// digests differently, so the same tool-call id reused for new params is catchable.
func TestParseActionCallDigestStable(t *testing.T) {
	a, err := ParseActionCall([]byte(`{"call":{"call_id":"c"},"name":"shadway_action","tool_call_id":"tc","args":{"action":"email.search","params":{"a":1,"b":2}}}`))
	if err != nil {
		t.Fatalf("parse a: %v", err)
	}
	b, err := ParseActionCall([]byte(`{"call":{"call_id":"c"},"name":"shadway_action","tool_call_id":"tc","args":{"action":"email.search","params":{"b":2,"a":1}}}`))
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	if a.ParamsDigest != b.ParamsDigest {
		t.Fatalf("reordered params digested differently: %s vs %s", a.ParamsDigest, b.ParamsDigest)
	}

	c, err := ParseActionCall([]byte(`{"call":{"call_id":"c"},"name":"shadway_action","tool_call_id":"tc","args":{"action":"email.search","params":{"a":1,"b":3}}}`))
	if err != nil {
		t.Fatalf("parse c: %v", err)
	}
	if a.ParamsDigest == c.ParamsDigest {
		t.Fatal("different params digested identically")
	}
}

// TestParseActionCallEmptyParams proves an action with no arguments still parses to
// a well-formed, dedupe-able empty object rather than a nil payload.
func TestParseActionCallEmptyParams(t *testing.T) {
	got, err := ParseActionCall([]byte(`{"call":{"call_id":"c"},"name":"shadway_action","tool_call_id":"tc","args":{"action":"phone.get_call"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if string(got.Params) != "{}" {
		t.Fatalf("params = %s, want {}", got.Params)
	}
	if got.ParamsDigest == "" {
		t.Fatal("empty params still need a digest")
	}
}
