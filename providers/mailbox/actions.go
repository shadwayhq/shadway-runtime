package mailbox

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// f64 returns a pointer to a float64 literal, for the numeric ParamSpec
// bounds.
func f64(v float64) *float64 { return &v }

// Resource ceilings are part of the capability contract, not backend tuning:
// model-authored input and durable output must remain bounded before either
// can amplify into network, workflow, or ledger storage.
const (
	maxMessageBodyBytes = 64 << 10
	maxThreadMessages   = 100
	maxThreadBodyBytes  = 64 << 10
	// maxSearchResults bounds one mailbox.search: a model needs a shortlist to
	// choose from, not the whole mailbox, and each hit costs a normalized row.
	maxSearchResults = 25
	// maxSnippetBytes bounds each search hit's body preview. The full message
	// is one read_thread away; the snippet only has to let the model choose.
	maxSnippetBytes = 1 << 10
)

// Action names — the capability vocabulary this provider executes.
const (
	// ActionSend starts a new conversation.
	ActionSend = "mailbox.send"
	// ActionReply continues an existing one.
	ActionReply = "mailbox.reply"
	// ActionReadThread reads a conversation's messages.
	ActionReadThread = "mailbox.read_thread"
	// ActionSearch finds messages matching a query.
	ActionSearch = "mailbox.search"
	// ActionGetAttachment fetches one attachment as an artifact.
	ActionGetAttachment = "mailbox.get_attachment"
)

// Channel-level failure codes — the closed Result.Err set this provider
// emits, joining the SDK's shape-rejection codes (unknown_action,
// invalid_params) and no_grant. Stable and classifiable; never a raw vendor
// error string.
const (
	// ErrCodeSendRejected: the backend definitively refused the send/reply.
	// The effect did not happen; the planner may revise and retry.
	ErrCodeSendRejected = "send_rejected"
	// ErrCodeSendIndeterminate: the send/reply MAY have happened (timeout,
	// upstream 5xx). Carried with Indeterminate=true so the binding's
	// reconciler goes and looks instead of anyone blindly retrying.
	ErrCodeSendIndeterminate = "send_indeterminate"
	// ErrCodeReadFailed: a thread read failed. Reads are idempotent, so this
	// is always safe to retry.
	ErrCodeReadFailed = "read_failed"
	// ErrCodeSearchFailed: a mailbox search failed. Searches are idempotent
	// and always safe to retry.
	ErrCodeSearchFailed = "search_failed"
	// ErrCodeAttachmentFailed: an attachment fetch failed — not found, the
	// toolkit cannot return bytes, or a transport error. Fetches are
	// idempotent and safe to retry.
	ErrCodeAttachmentFailed = "attachment_failed"
	// ErrCodeAttachmentRejected: the attachment's declared media type is not
	// in the allowlist, so its bytes were not fetched.
	ErrCodeAttachmentRejected = "attachment_rejected"
)

// Actions is the declared vocabulary the proxy validates every proposal
// against (bound via the provider's Descriptor). Ceilings are protocol
// bounds: 998 bytes is RFC 5322's line limit for a subject; 32 recipients
// keeps a model-authored blast radius small without constraining real use.
var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name:        ActionSend,
		Description: "Send a new email from the connected mailbox, starting a new conversation.",
		Effect:      shadway.EffectWrite,
		// A resend to the same recipients is the same attempt whatever its subject
		// or body: an address that bounced does not start working with new wording.
		Repeat: &shadway.RepeatPolicy{IdentityFields: []string{"to"}},
		Params: []shadway.ParamSpec{
			{Key: "to", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, Required: true, MaxLen: 32,
				Description: "Recipient addresses; the first is the primary recipient."},
			{Key: "subject", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: 998,
				Description: "Subject line."},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxMessageBodyBytes,
				Description: "Message body (plain text unless html is true). End with a sign-off and first name; the sender's full signature is added below it, so don't write one."},
			{Key: "cc", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, MaxLen: 32, Description: "CC addresses."},
			{Key: "bcc", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, MaxLen: 32, Description: "BCC addresses."},
			{Key: "html", Type: shadway.ParamBoolean, Role: shadway.RoleNone, Description: "Treat body as HTML."},
			{Key: "attachments", Type: shadway.ParamStringList, Role: shadway.RoleNone, MaxLen: 10,
				Description: "Files to attach, by the artifact ids this job's reads returned (an email attachment, a file). Up to 25 MB in all."},
		},
		Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "The sent message's id."},
			{Key: "thread_id", Type: shadway.ParamString, Required: true,
				Description: "The conversation id — the correlation key inbound replies carry."},
			{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipients, as sent."},
			{Key: "subject", Type: shadway.ParamString, Required: true, Description: "Subject, as sent."},
		},
	},
	shadway.ActionSpec{
		Name:        ActionReply,
		Description: "Reply within an existing conversation; the thread's subject is reused.",
		Effect:      shadway.EffectWrite,
		Repeat:      &shadway.RepeatPolicy{IdentityFields: []string{"thread_id"}},
		Params: []shadway.ParamSpec{
			{Key: "thread_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true,
				Description: "The conversation to reply in (from a prior send's output or a received event)."},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxMessageBodyBytes,
				Description: "Reply body (plain text unless html is true). End with a sign-off and first name; the sender's full signature is added below it, so don't write one."},
			{Key: "to", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, Required: true, MaxLen: 32,
				Description: "Recipient addresses; the first is the primary recipient."},
			{Key: "last_message_id", Type: shadway.ParamString, Role: shadway.RoleRecord,
				Description: "The newest message's id from a received event; required by mailboxes whose replies are message-addressed."},
			{Key: "html", Type: shadway.ParamBoolean, Role: shadway.RoleNone, Description: "Treat body as HTML."},
			{Key: "attachments", Type: shadway.ParamStringList, Role: shadway.RoleNone, MaxLen: 10,
				Description: "Files to attach, by the artifact ids this job's reads returned (an email attachment, a file). Up to 25 MB in all."},
		},
		Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "The sent reply's id."},
			{Key: "thread_id", Type: shadway.ParamString, Required: true, Description: "The conversation id."},
			{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipients, as sent."},
		},
	},
	shadway.ActionSpec{
		Name:        ActionReadThread,
		Description: "Read a conversation's messages, oldest first.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "thread_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true,
				Description: "The conversation to read."},
		},
		Output: []shadway.ParamSpec{
			{Key: "thread_id", Type: shadway.ParamString, Required: true, Description: "The conversation id."},
			{Key: "messages", Type: shadway.ParamObjectList, Required: true, MaxLen: maxThreadMessages,
				Description: "Array of {message_id, rfc_message_id, from, to, subject, body_text, sent_at, attachments} objects, oldest first."},
			{Key: "truncated", Type: shadway.ParamBoolean, Required: true,
				Description: "Whether older messages or message-body bytes were omitted to keep the result bounded."},
		},
		Idempotent: true,
	},
	shadway.ActionSpec{
		Name:        ActionSearch,
		Description: "Search the connected mailbox for messages. Returns a bounded shortlist newest first; read a thread or fetch an attachment to go deeper.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "query", Type: shadway.ParamString, Role: shadway.RoleNone, Required: true, MaxLen: 512,
				Description: "Search terms in the mailbox's own query syntax (for example a sender, subject words, or \"has:attachment\")."},
			{Key: "after", Type: shadway.ParamString, Role: shadway.RoleNone,
				Description: "Only messages sent at or after this RFC 3339 time."},
			{Key: "before", Type: shadway.ParamString, Role: shadway.RoleNone,
				Description: "Only messages sent before this RFC 3339 time."},
			{Key: "max_results", Type: shadway.ParamInteger, Role: shadway.RoleNone, Min: f64(1), Max: f64(maxSearchResults),
				Description: "Maximum hits to return (default 10)."},
		},
		Output: []shadway.ParamSpec{
			{Key: "messages", Type: shadway.ParamObjectList, Required: true, MaxLen: maxSearchResults,
				Description: "Array of {message_id, thread_id, from, to, subject, snippet, sent_at, attachments} objects, newest first."},
			{Key: "truncated", Type: shadway.ParamBoolean, Required: true,
				Description: "Whether the mailbox had more hits than were returned."},
		},
		Idempotent: true,
	},
	shadway.ActionSpec{
		Name:        ActionGetAttachment,
		Description: "Fetch one attachment from a message as an artifact. Give the message id and the attachment id from a read_thread or search result.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true,
				Description: "The message the attachment belongs to."},
			{Key: "attachment_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true,
				Description: "The attachment to fetch, from a message's attachments list."},
		},
		// The stored attachment's handle arrives under the platform's standard
		// "artifacts" output, added by the runtime after the fetch; the channel
		// itself emits only the declared metadata.
		Output: []shadway.ParamSpec{
			{Key: "filename", Type: shadway.ParamString, Required: true, Description: "The attachment's filename."},
			{Key: "media_type", Type: shadway.ParamString, Required: true, Description: "The attachment's media type."},
		},
		Idempotent: true,
	},
)

// attachmentMediaAllowed reports whether an attachment's declared media type
// may be fetched. The list is the document and image families a case needs;
// anything else (an executable, an unknown binary) is refused before its bytes
// are pulled, so a mandate cannot be steered into fetching arbitrary content.
func attachmentMediaAllowed(mediaType string) bool {
	base := mediaType
	if i := strings.IndexByte(base, ';'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToLower(strings.TrimSpace(base))
	switch base {
	case "application/pdf",
		"text/plain", "text/csv", "text/html",
		"application/msword",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.ms-excel",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"image/png", "image/jpeg", "image/gif", "image/webp", "image/tiff":
		return true
	}
	return false
}
