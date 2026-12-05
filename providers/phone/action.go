package phone

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// The synchronous mid-call action gate. A managed Retell agent calls the
// shadway_action custom function to run an ordinary Shadway action while the call
// is live: an inline lookup, a guarded external effect. Retell POSTs the call, the
// requested action and its params, and the tool-call id, then feeds the JSON
// response back to the agent as the function result. Like the commit gate it is not
// a Translator: there is no event to route, the control plane authorizes and runs
// the action and answers synchronously.
//
// Unlike the commit gate, which only authorizes the agent to speak a commitment,
// this gate actually runs the action through the ordinary authority pipeline. The
// dialogue that produced the params is attacker-controlled, so the runtime seeds an
// untrusted baseline; this parser only decodes the request shape.

// ActionFunctionName is the custom-function name the managed agent calls to invoke
// an action. A request naming any other function is refused, so the endpoint gates
// exactly the one action surface.
const ActionFunctionName = "shadway_action"

// ActionRequest is the parsed live-action request. OperationID is the execution key
// the placement wrote into call metadata; the control plane resolves it (or the call
// id) to the owning operation. ToolCallID makes the request idempotent: a redelivered
// or retried call must resolve to the same invocation and the same answer.
//
// ParamsDigest is the fingerprint of the canonical params. The dedupe stores it with
// the first claim, so a redelivery that reuses a tool-call id with different params
// is a caller integrity failure the handler can catch rather than silently answer
// from the original.
type ActionRequest struct {
	CallID       string
	OperationID  string
	ToolCallID   string
	Name         string
	ActionName   string
	Params       []byte
	ParamsDigest string
	// Use is the raw JSON purpose the agent declared for this lookup: the question it
	// must answer for the counterparty and the bounded shape the answer must take. The
	// runtime uses it to release only a minimal derived fact from restricted data
	// rather than the underlying result. Empty when the agent declared none.
	Use []byte
}

// ActionResult is the outcome the handler reports back to the agent. It maps the
// invocation's terminal state to a stable token the agent's prompt is written
// against, plus a line to speak.
const (
	// ActionOK is a completed action; Data carries its structured result.
	ActionOK = "ok"
	// ActionPending is an action still running past the synchronous budget. The agent
	// acknowledges and continues; the result is delivered later through the live path.
	ActionPending = "pending"
	// ActionDenied is an action the authority pipeline refused, or one the handler
	// could not correlate. The agent states the refusal and moves on.
	ActionDenied = "denied"
	// ActionError is a definite or indeterminate execution failure. The agent should
	// not claim success.
	ActionError = "error"
)

// ActionResponse is the synchronous body returned to Retell and fed to the agent:
// the result token it acts on, an optional line to speak, and the structured result
// for a completed action.
type ActionResponse struct {
	Result string          `json:"result"`
	Say    string          `json:"say,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
	// Code is the stable denial or error category, so the agent's prompt can react to
	// a class of refusal without parsing the spoken line.
	Code string `json:"code,omitempty"`
}

// actionRequest is Retell's custom-function webhook body for the action gate. call
// carries the live call and its metadata; args carries the action name and its
// params the agent supplied.
type actionWebhook struct {
	Call struct {
		CallID   string            `json:"call_id"`
		Metadata map[string]string `json:"metadata"`
	} `json:"call"`
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id"`
	Args       struct {
		Action string          `json:"action"`
		Params json.RawMessage `json:"params"`
		Use    json.RawMessage `json:"use"`
	} `json:"args"`
}

// ParseActionCall decodes a verified action request. It requires the call id and
// tool-call id, without which the gate can neither correlate nor stay idempotent,
// the action name, without which there is nothing to run, and refuses any function
// other than the action gate.
//
// It canonicalizes the params so the stored digest is stable across the whitespace
// and key ordering a provider may vary between deliveries: two deliveries with the
// same meaning digest identically, and a genuinely different payload does not.
func ParseActionCall(body []byte) (ActionRequest, error) {
	var req actionWebhook
	if err := json.Unmarshal(body, &req); err != nil {
		return ActionRequest{}, fmt.Errorf("phone: decode action webhook: %w", err)
	}
	if req.Name != ActionFunctionName {
		return ActionRequest{}, fmt.Errorf("phone: action webhook names function %q, want %s", req.Name, ActionFunctionName)
	}
	if req.ToolCallID == "" {
		req.ToolCallID = toolCallID(body)
	}
	if req.Call.CallID == "" || req.ToolCallID == "" {
		return ActionRequest{}, fmt.Errorf("phone: action webhook missing call id or tool call id")
	}
	if req.Args.Action == "" {
		return ActionRequest{}, fmt.Errorf("phone: action webhook missing action name")
	}

	params, digest, err := canonicalizeParams(req.Args.Params)
	if err != nil {
		return ActionRequest{}, err
	}
	return ActionRequest{
		CallID: req.Call.CallID, OperationID: req.Call.Metadata[metadataOperationID],
		ToolCallID: req.ToolCallID, Name: req.Name, ActionName: req.Args.Action,
		Params: params, ParamsDigest: digest, Use: useOrNil(req.Args.Use),
	}, nil
}

// useOrNil returns the declared purpose as canonical JSON, or nil when the agent
// declared none, so an absent purpose is stored as null rather than "null".
func useOrNil(raw json.RawMessage) []byte {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return raw
}

// canonicalizeParams decodes and re-encodes the params so equal payloads produce
// equal bytes and one stable digest. Absent params become an empty object, so an
// action with no arguments still has a well-formed, dedupe-able shape.
func canonicalizeParams(raw json.RawMessage) (params []byte, digest string, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		params = []byte("{}")
	} else {
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, "", fmt.Errorf("phone: decode action params: %w", err)
		}
		// json.Marshal emits object keys in sorted order, which is the canonical form
		// the digest and the persisted params both use.
		params, err = json.Marshal(decoded)
		if err != nil {
			return nil, "", fmt.Errorf("phone: encode action params: %w", err)
		}
	}
	sum := sha256.Sum256(params)
	return params, hex.EncodeToString(sum[:]), nil
}

// EncodeActionResponse renders the outcome as Retell's function-result body.
func EncodeActionResponse(r ActionResponse) ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("phone: encode action response: %w", err)
	}
	return raw, nil
}
