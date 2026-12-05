package phone

import (
	"encoding/json"
	"fmt"
)

// RecordConsentFunctionName is the custom-function name the voice agent calls
// with the person's answer to "may I record this call?". It runs no action:
// the runtime records the answer, and a "no" means neither the recording nor
// the transcript is kept once the call ends.
const RecordConsentFunctionName = "shadway_record_consent"

// RecordConsent is a parsed consent report.
type RecordConsent struct {
	CallID      string
	OperationID string
	ToolCallID  string
	Agreed      bool
}

// recordConsentWebhook is Retell's custom-function webhook body for the
// consent report.
type recordConsentWebhook struct {
	Call struct {
		CallID   string            `json:"call_id"`
		Metadata map[string]string `json:"metadata"`
	} `json:"call"`
	Name       string `json:"name"`
	ToolCallID string `json:"tool_call_id"`
	Args       struct {
		Agreed *bool `json:"agreed"`
	} `json:"args"`
}

// ParseRecordConsent decodes a verified consent report. It requires the call
// id and an explicit answer: a report that does not say yes or no records
// nothing, so a recording is never kept on a guess.
func ParseRecordConsent(body []byte) (RecordConsent, error) {
	var req recordConsentWebhook
	if err := json.Unmarshal(body, &req); err != nil {
		return RecordConsent{}, fmt.Errorf("phone: decode consent webhook: %w", err)
	}
	if req.Name != RecordConsentFunctionName {
		return RecordConsent{}, fmt.Errorf("phone: consent webhook names function %q, want %s", req.Name, RecordConsentFunctionName)
	}
	if req.Call.CallID == "" {
		return RecordConsent{}, fmt.Errorf("phone: consent webhook missing call id")
	}
	if req.Args.Agreed == nil {
		return RecordConsent{}, fmt.Errorf("phone: consent webhook missing the answer")
	}
	return RecordConsent{
		CallID: req.Call.CallID, OperationID: req.Call.Metadata[metadataOperationID],
		ToolCallID: req.ToolCallID, Agreed: *req.Args.Agreed,
	}, nil
}
