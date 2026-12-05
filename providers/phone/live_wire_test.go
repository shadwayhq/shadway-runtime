package phone

import (
	"encoding/json"
	"testing"
)

// TestLiveRequestWireShape pins the JSON body the provider sends to Retell's
// /v2/update-live-call. Retell nests overrides under fields_to_override and agent
// control under call_control; getting this shape wrong silently no-ops a live
// update, so the contract is asserted byte-for-byte against the documented body.
func TestLiveRequestWireShape(t *testing.T) {
	cases := []struct {
		name   string
		update LiveUpdate
		want   string
	}{
		{
			name: "variables and context and trigger",
			update: LiveUpdate{
				DynamicVariables:  map[string]string{"max_spend_minor": "2500"},
				AdditionalContext: "The commitment was approved.",
				TriggerResponse:   true,
			},
			want: `{"fields_to_override":{"override_dynamic_variables":{"max_spend_minor":"2500"}},` +
				`"call_control":{"additional_context":"The commitment was approved.","trigger_response":true}}`,
		},
		{
			name:   "variables only omits call_control",
			update: LiveUpdate{DynamicVariables: map[string]string{"prohibitions": "no refunds"}},
			want:   `{"fields_to_override":{"override_dynamic_variables":{"prohibitions":"no refunds"}}}`,
		},
		{
			name:   "trigger only still rides call_control",
			update: LiveUpdate{TriggerResponse: true},
			want:   `{"call_control":{"trigger_response":true}}`,
		},
		{
			// Retell requires additional_context to be non-empty (minLength 1); an
			// empty one must be omitted rather than sent and rejected.
			name:   "empty context is omitted",
			update: LiveUpdate{AdditionalContext: "", TriggerResponse: true},
			want:   `{"call_control":{"trigger_response":true}}`,
		},
		{
			name:   "empty update sends neither object",
			update: LiveUpdate{},
			want:   `{}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(liveRequest(tc.update))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(raw) != tc.want {
				t.Fatalf("wire body = %s, want %s", raw, tc.want)
			}
		})
	}
}
