package composio

// Trigger normalization: turning a verified delivery envelope into the
// neutral inbound-message shape the provider's translator emits. The
// per-toolkit divergence is stark and lives HERE, behind the internal
// boundary: the Gmail trigger polls and delivers a rich payload; the Outlook
// trigger pushes in realtime but delivers only a message id, forcing a
// follow-up fetch the caller performs through the account's mailer.

import (
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// New-message trigger slugs, one per toolkit.
const (
	gmailNewMessageSlug   = "GMAIL_NEW_GMAIL_MESSAGE"
	outlookNewMessageSlug = "OUTLOOK_MESSAGE_TRIGGER"
)

// NewMessageTrigger returns the trigger to enable for a toolkit's inbound
// mail — slug plus its per-toolkit configuration — and whether the toolkit
// has one. The Gmail trigger is a poll and takes a label scope and interval;
// the Outlook trigger is a push and needs none.
func NewMessageTrigger(toolkit string) (slug string, config map[string]any, ok bool) {
	switch toolkit {
	case ToolkitGmail:
		return gmailNewMessageSlug, map[string]any{"labelIds": "INBOX", "interval": 1}, true
	case ToolkitOutlook:
		return outlookNewMessageSlug, nil, true
	}
	return "", nil, false
}

// InboundMessage is one normalized new-message occurrence.
type InboundMessage struct {
	// Account reconstructs who received it, from the envelope's metadata.
	Account mail.Account
	// Message is the normalized email. When NeedsFetch is true it carries
	// only MessageID and the caller must FetchMessage through the account's
	// mailer to fill it (and learn its ThreadID).
	Message mail.Message
	// NeedsFetch marks an id-only delivery (see package comment).
	NeedsFetch bool
}

// ParseTrigger interprets a verified envelope. ok=false with a nil error
// means "authentic but not a new-message trigger we route" — the caller
// acknowledges and drops it.
func ParseTrigger(env Envelope) (InboundMessage, bool, error) {
	var toolkit string
	switch env.Metadata.TriggerSlug {
	case gmailNewMessageSlug:
		toolkit = ToolkitGmail
	case outlookNewMessageSlug:
		toolkit = ToolkitOutlook
	default:
		return InboundMessage{}, false, nil
	}

	var data map[string]any
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			return InboundMessage{}, false, fmt.Errorf("mailbox: parse trigger payload: %w", err)
		}
	}

	msg := InboundMessage{
		Account: mail.Account{
			Toolkit:      toolkit,
			UserID:       env.Metadata.UserID,
			ConnectionID: env.Metadata.ConnectedAccountID,
		},
	}
	switch toolkit {
	case ToolkitGmail:
		msg.Message = gmailMessage(data)
	case ToolkitOutlook:
		msg.Message = mail.Message{MessageID: str(data, "id", "message_id")}
		msg.NeedsFetch = true
	}
	if msg.Message.MessageID == "" {
		return InboundMessage{}, false, fmt.Errorf("mailbox: trigger payload carries no message id")
	}
	return msg, true, nil
}
