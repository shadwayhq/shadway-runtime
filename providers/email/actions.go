package email

import "github.com/shadwayhq/shadway-runtime"

// Resource ceilings are part of the capability contract, not backend tuning:
// model-authored input must stay bounded before it can amplify into network,
// ledger, or sealed-body storage. 64 KiB is the deliberate authored-body
// ceiling shared with the mailbox provider; the recipient and subject bounds
// are RFC 5322 protocol limits, not vendor tuning.
const (
	maxBodyBytes    = 64 << 10
	maxRecipients   = 32
	maxSubjectBytes = 998
)

// Action names — the capability vocabulary this provider executes.
const (
	// ActionSend sends a new outbound email.
	ActionSend = "email.send"
	// ActionGetDelivery reads the delivery disposition of a prior send.
	ActionGetDelivery = "email.get_delivery"
)

// Channel-level failure codes — the closed Result.Err set this provider emits,
// joining the SDK's shape-rejection codes (unknown_action, invalid_params).
// Stable and classifiable; never a raw vendor error string.
const (
	// ErrCodeSendRejected: Resend definitively refused the send (a 4xx, or an
	// idempotency payload mismatch). The effect did not happen; the planner may
	// revise and retry.
	ErrCodeSendRejected = "send_rejected"
	// ErrCodeRateLimited: Resend throttled the send (429). No effect; safe to
	// retry after a backoff.
	ErrCodeRateLimited = "rate_limited"
	// ErrCodeSendIndeterminate: the send MAY have happened (timeout, upstream
	// 5xx, or a claim older than the vendor's idempotency-key retention window).
	// Carried with Indeterminate=true so the binding's reconciler goes and looks
	// instead of anyone blindly retrying.
	ErrCodeSendIndeterminate = "send_indeterminate"
	// ErrCodeReadFailed: a delivery read failed, or the caller does not own the
	// message it named. Reads are idempotent, so a transport failure is always
	// safe to retry; an ownership failure will keep failing until the id is one
	// the caller actually sent.
	ErrCodeReadFailed = "read_failed"
)

// Delivery statuses — the exhaustive normalization of Resend's delivery
// lifecycle that email.get_delivery reports. Opens and clicks are engagement,
// not delivery, and normalize to "delivered"; a suppression is its own
// terminal outcome the planner must be able to see.
const (
	StatusSent       = "sent"       // accepted by Resend, not yet delivered
	StatusDelivered  = "delivered"  // accepted by the recipient's server
	StatusDelayed    = "delayed"    // transient deferral, still in flight
	StatusBounced    = "bounced"    // hard rejection by the recipient's server
	StatusComplained = "complained" // recipient marked it as spam
	StatusFailed     = "failed"     // Resend could not send it
	StatusSuppressed = "suppressed" // withheld: the address is on the suppression list
)

// Actions is the declared vocabulary the proxy validates every proposal
// against (bound via the provider's Descriptor). There is deliberately no
// "from" parameter: the sending identity comes from the task's credential (the
// packed [Sender]), never from model-authored input — the model cannot choose
// who an email appears to be from.
var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name:        ActionSend,
		Description: "Send a new outbound email. The sending address is fixed by the task's grant, not chosen here.",
		Effect:      shadway.EffectWrite,
		Repeat:      &shadway.RepeatPolicy{IdentityFields: []string{"to"}},
		Params: []shadway.ParamSpec{
			{Key: "to", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, Required: true, MaxLen: maxRecipients,
				Description: "Recipient addresses; the first is the primary recipient."},
			{Key: "subject", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxSubjectBytes,
				Description: "Subject line."},
			{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxBodyBytes,
				Description: "Message body (plain text unless html is true). End with a sign-off and first name; the sender's full signature is added below it, so don't write one."},
			{Key: "cc", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, MaxLen: maxRecipients, Description: "CC addresses."},
			{Key: "bcc", Type: shadway.ParamStringList, Role: shadway.RoleRecipient, MaxLen: maxRecipients, Description: "BCC addresses."},
			{Key: "reply_to", Type: shadway.ParamString, Role: shadway.RoleNone,
				Description: "Reply-To address. A hosted task may have this overridden to its connected mailbox so replies route back."},
			{Key: "html", Type: shadway.ParamBoolean, Role: shadway.RoleNone, Description: "Treat body as HTML."},
			{Key: "attachments", Type: shadway.ParamStringList, Role: shadway.RoleNone, MaxLen: 10,
				Description: "Files to attach, by the artifact ids this job's reads returned (an email attachment, a file). Up to 25 MB in all."},
		},
		Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true,
				Description: "Resend's message id — the key inbound delivery events carry, and the handle email.get_delivery takes."},
			{Key: "rfc_message_id", Type: shadway.ParamString,
				Description: "The RFC 5322 Message-ID (brackets stripped); '' until enrichment resolves it. The bridge a reply carries in In-Reply-To."},
			{Key: "from", Type: shadway.ParamString, Required: true, Description: "The sending address, as sent."},
			{Key: "to", Type: shadway.ParamStringList, Required: true, Description: "Recipients, as sent."},
			{Key: "subject", Type: shadway.ParamString, Required: true, Description: "Subject, as sent."},
		},
	},
	shadway.ActionSpec{
		Name:        ActionGetDelivery,
		Description: "Read the current delivery disposition of a message this task sent.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true,
				Description: "The message id from a prior email.send output. Must be one this task sent."},
		},
		Output: []shadway.ParamSpec{
			{Key: "message_id", Type: shadway.ParamString, Required: true, Description: "The message id read."},
			{Key: "status", Type: shadway.ParamString, Required: true,
				Enum:        []string{StatusSent, StatusDelivered, StatusDelayed, StatusBounced, StatusComplained, StatusFailed, StatusSuppressed},
				Description: "Delivery disposition: sent, delivered, delayed, bounced, complained, failed, or suppressed."},
		},
		Idempotent: true,
	},
)
