package phone

import (
	"encoding/json"
	"fmt"
)

// The synchronous mid-call commitment gate. A managed Retell agent calls the
// shadway_commit custom function before it states anything binding (an enrollment,
// a purchase, a cancellation). Retell POSTs the call, the args, and the tool-call
// id, and feeds the JSON response back to the agent as the function result. It is
// not a Translator (there is no event to route); the control plane runs the gate
// and answers synchronously, so the agent hears the verdict on its next turn.

// CommitFunctionName is the custom-function name the managed agent is configured to
// call. A request for any other function is refused, so the endpoint gates exactly
// the one commitment surface.
const CommitFunctionName = "shadway_commit"

// CommitCall is the parsed commitment request. OperationID is the execution key the
// placement wrote into call metadata; the control plane resolves it (or the call id)
// to the operation. ToolCallID makes the request idempotent: an interrupted call
// still lands, so the gate must return the same verdict for the same tool-call id.
type CommitCall struct {
	CallID        string
	OperationID   string
	ToolCallID    string
	Name          string
	Kind          string
	Summary       string
	AmountMinor   int64
	EffectiveDate string
}

// CommitResponse is the synchronous verdict returned to Retell and fed to the agent:
// the result it acts on and an optional line to speak.
type CommitResponse struct {
	Result string `json:"result"`
	Say    string `json:"say,omitempty"`
}

// commitRequest is Retell's custom-function webhook body shape. call carries the
// live call and its metadata; args are the function arguments the agent supplied.
type commitRequest struct {
	Call struct {
		CallID   string            `json:"call_id"`
		Metadata map[string]string `json:"metadata"`
	} `json:"call"`
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id"`
	Args       struct {
		Kind          string `json:"kind"`
		Summary       string `json:"summary"`
		AmountMinor   int64  `json:"amount_minor"`
		EffectiveDate string `json:"effective_date"`
	} `json:"args"`
}

// ParseCommitCall decodes a verified commitment request. It requires the call id and
// tool-call id, without which the gate can neither correlate nor stay idempotent, and
// refuses any function other than the commitment gate.
func ParseCommitCall(body []byte) (CommitCall, error) {
	var req commitRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return CommitCall{}, fmt.Errorf("phone: decode commit webhook: %w", err)
	}
	if req.Name != CommitFunctionName {
		return CommitCall{}, fmt.Errorf("phone: commit webhook names function %q, want %s", req.Name, CommitFunctionName)
	}
	if req.ToolCallID == "" {
		req.ToolCallID = toolCallID(body)
	}
	if req.Call.CallID == "" || req.ToolCallID == "" {
		return CommitCall{}, fmt.Errorf("phone: commit webhook missing call id or tool call id")
	}
	kind := req.Args.Kind
	if kind == "" {
		kind = "commit"
	}
	return CommitCall{
		CallID: req.Call.CallID, OperationID: req.Call.Metadata[metadataOperationID],
		ToolCallID: req.ToolCallID, Name: req.Name, Kind: kind,
		Summary: req.Args.Summary, AmountMinor: req.Args.AmountMinor, EffectiveDate: req.Args.EffectiveDate,
	}, nil
}

// EncodeCommitResponse renders the verdict as Retell's function-result body.
func EncodeCommitResponse(r CommitResponse) ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("phone: encode commit response: %w", err)
	}
	return raw, nil
}
