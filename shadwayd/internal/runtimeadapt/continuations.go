package runtimeadapt

import (
	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
)

// ContinuationDeriver opens a causal wait from a successful outbound action. It
// is deliberately capability-aware and conservative: only actions that actually
// start a two-way exchange (a sent or replied email) or place a durable
// operation open a wait, keyed on the same correlation ingress and the operation
// runtime resolve their wakes through. Everything else opens nothing, so a wait
// can exist only where a real reply or runtime wake could arrive.
type ContinuationDeriver struct{}

var _ agent.ContinuationDeriver = ContinuationDeriver{}

func NewContinuationDeriver() ContinuationDeriver { return ContinuationDeriver{} }

// Derive returns the continuation a successful action opens. A placement-mode
// action (result carries an OperationPlacement) opens an operation wait, keyed
// on the operation id the runtime carries in its wakes. A mailbox send or reply
// opens an external-reply wait on the thread the message landed in. The
// correlation and message ids come from the channel receipt (result), never from
// the model; the recipient comes from the action's resolved audience. Every
// other action opens nothing.
func (ContinuationDeriver) Derive(action shadway.Action, result shadway.Result) []agent.Continuation {
	// A placement is checked before the capability switch: any capability can
	// declare Execution: operation, so the operation wait keys on the placement
	// receipt, not on the action name.
	if op := result.Operation; op != nil && op.ID != "" {
		return []agent.Continuation{{
			Kind:        agent.ContinuationOperation,
			Capability:  action.Name,
			Correlation: "operation:" + op.ID,
			OperationID: op.ID,
			Recipient:   firstAudience(action.Audience),
		}}
	}
	switch action.Name {
	case emailSendAction, "mailbox.send", "mailbox.reply":
	case "sms.send", "sms.reply":
		return smsContinuation(action, result)
	default:
		return nil
	}
	threadID := outputString(result.Output, "thread_id")
	if threadID == "" {
		return nil
	}
	return []agent.Continuation{{
		Kind:              agent.ContinuationExternalReply,
		Capability:        mailboxNamespace,
		Correlation:       "thread:" + threadID,
		OutboundMessageID: outputString(result.Output, "message_id"),
		Recipient:         firstAudience(action.Audience),
	}}
}

// smsContinuation opens a reply wait on the conversation a text went out on.
// SMS has no thread id, so the conversation (contact address and workspace
// number) is the thread. The SMS router delivers a reply to the job linked to
// that conversation, which is what satisfies this wait.
func smsContinuation(action shadway.Action, result shadway.Result) []agent.Continuation {
	conversationID := outputString(result.Output, "conversation_id")
	if conversationID == "" {
		return nil
	}
	return []agent.Continuation{{
		Kind:              agent.ContinuationExternalReply,
		Capability:        "sms",
		Correlation:       "conversation:" + conversationID,
		OutboundMessageID: outputString(result.Output, "message_id"),
		Recipient:         firstAudience(action.Audience),
	}}
}

func outputString(out map[string]any, key string) string {
	if out == nil {
		return ""
	}
	s, _ := out[key].(string)
	return s
}

func firstAudience(audience []string) string {
	for _, a := range audience {
		if a != "" {
			return a
		}
	}
	return ""
}
