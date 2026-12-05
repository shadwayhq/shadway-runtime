package phone

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// functionCall is the part of Retell's custom-function webhook every gate
// reads to correlate and dedupe a call. Retell's body is name, call and args:
// it carries no top-level tool_call_id, so the id comes from the call's own
// transcript, where each invocation is listed with its id.
type functionCall struct {
	Call struct {
		CallID     string                  `json:"call_id"`
		Metadata   map[string]string       `json:"metadata"`
		Transcript []retell.TranscriptItem `json:"transcript_with_tool_calls"`
	} `json:"call"`
	Name       string          `json:"name"`
	ToolCallID string          `json:"tool_call_id"`
	Args       json.RawMessage `json:"args"`
}

// toolCallID names one function call so a redelivery of it is recognized as
// the same call. It prefers an explicit id, then the latest invocation of
// this function in the call's transcript whose arguments match, and last a
// digest of the call, function and arguments, which a redelivery repeats.
func toolCallID(body []byte) string {
	var fc functionCall
	if err := json.Unmarshal(body, &fc); err != nil || fc.Call.CallID == "" {
		return ""
	}
	if fc.ToolCallID != "" {
		return fc.ToolCallID
	}
	args := canonicalJSON(fc.Args)
	for i := len(fc.Call.Transcript) - 1; i >= 0; i-- {
		t := fc.Call.Transcript[i]
		if t.Role == "tool_call_invocation" && t.Name == fc.Name && t.ToolCallID != "" &&
			canonicalJSON(json.RawMessage(t.Arguments)) == args {
			return t.ToolCallID
		}
	}
	sum := sha256.Sum256([]byte(fc.Call.CallID + "\x00" + fc.Name + "\x00" + args))
	return "derived_" + hex.EncodeToString(sum[:16])
}

// canonicalJSON re-encodes raw JSON with sorted keys and no spacing, so the
// same arguments compare equal however a delivery formats them. Input that
// isn't JSON is returned as given.
func canonicalJSON(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(out)
}
