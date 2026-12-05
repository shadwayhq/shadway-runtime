package phone

import (
	"encoding/json"
	"fmt"
)

// The synchronous mid-call input gate. A managed Retell agent calls the
// shadway_request_input custom function when it needs a value only the principal
// can supply mid-call: an account number to read back, a one-time code, a decision
// the person on the other end cannot give. Unlike shadway_action it runs no action;
// it opens an input need the app answers, and the answer is delivered back into the
// live call once, governed like any other value that reaches the counterparty.
//
// Like the action gate, the dialogue that produced the request is attacker
// controlled, so this parser only decodes the request shape; the runtime decides
// what may be asked and what the answer may become.

// RequestInputFunctionName is the custom-function name the managed agent calls to
// ask the principal for a value. A request naming any other function is refused.
const RequestInputFunctionName = "shadway_request_input"

// InputField describes the one value an input request collects, so the app can
// render the right control and route the answer. Kind classifies the value (a plain
// text field, a number, a one-time code); Slot, when set, names a durable protected
// slot the answer belongs in rather than a one-shot the call consumes.
type InputField struct {
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	Kind  string `json:"kind"`
	Slot  string `json:"slot,omitempty"`
}

// RequestInputRequest is the parsed live input request. OperationID and ToolCallID
// play the same roles as in an action request: correlation to the owning operation
// and idempotency across a redelivery. Question is the human-readable ask surfaced
// to the principal; Field is what to collect; ExpiresInSeconds bounds how long the
// hold waits before it lapses.
type RequestInputRequest struct {
	CallID           string
	OperationID      string
	ToolCallID       string
	Name             string
	Question         string
	Field            InputField
	ExpiresInSeconds int
}

// requestInputWebhook is Retell's custom-function webhook body for the input gate.
type requestInputWebhook struct {
	Call struct {
		CallID   string            `json:"call_id"`
		Metadata map[string]string `json:"metadata"`
	} `json:"call"`
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id"`
	Args       struct {
		Question         string     `json:"question"`
		Field            InputField `json:"field"`
		ExpiresInSeconds int        `json:"expires_in_seconds"`
	} `json:"args"`
}

// ParseRequestInputCall decodes a verified input request. It requires the call id
// and tool-call id (for correlation and idempotency), a question (the ask has no
// meaning without one), and a field with a name and kind (there is nothing to
// collect otherwise), and refuses any function other than the input gate.
func ParseRequestInputCall(body []byte) (RequestInputRequest, error) {
	var req requestInputWebhook
	if err := json.Unmarshal(body, &req); err != nil {
		return RequestInputRequest{}, fmt.Errorf("phone: decode request_input webhook: %w", err)
	}
	if req.Name != RequestInputFunctionName {
		return RequestInputRequest{}, fmt.Errorf("phone: request_input webhook names function %q, want %s", req.Name, RequestInputFunctionName)
	}
	if req.ToolCallID == "" {
		req.ToolCallID = toolCallID(body)
	}
	if req.Call.CallID == "" || req.ToolCallID == "" {
		return RequestInputRequest{}, fmt.Errorf("phone: request_input webhook missing call id or tool call id")
	}
	if req.Args.Question == "" {
		return RequestInputRequest{}, fmt.Errorf("phone: request_input webhook missing question")
	}
	if req.Args.Field.Name == "" || req.Args.Field.Kind == "" {
		return RequestInputRequest{}, fmt.Errorf("phone: request_input webhook field missing name or kind")
	}
	return RequestInputRequest{
		CallID: req.Call.CallID, OperationID: req.Call.Metadata[metadataOperationID],
		ToolCallID: req.ToolCallID, Name: req.Name,
		Question: req.Args.Question, Field: req.Args.Field, ExpiresInSeconds: req.Args.ExpiresInSeconds,
	}, nil
}

// EncodeInputFields renders the collected field schema as the need's fields payload,
// the shape the app reads to render its input control. It is the canonical JSON the
// need carries, so a redelivery digests identically.
func EncodeInputFields(f InputField) ([]byte, error) {
	raw, err := json.Marshal([]InputField{f})
	if err != nil {
		return nil, fmt.Errorf("phone: encode input fields: %w", err)
	}
	return raw, nil
}
