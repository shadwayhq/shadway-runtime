package mailbox

import "github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"

// The provider's mailbox vocabulary. The definitions live in internal/mail —
// a leaf package both this package and the vendor backend implement against —
// and are re-exported here as aliases so the public surface is a single
// import path. See each type's documentation at its definition.
type (
	// Account identifies one connected mailbox (toolkit, tenant user,
	// connection handle). Identity, never secret material.
	Account = mail.Account
	// OutgoingMessage is one message to send.
	OutgoingMessage = mail.Outgoing
	// OutgoingFile is one file an outgoing message attaches.
	OutgoingFile = mail.File
	// ThreadRef addresses a conversation.
	ThreadRef = mail.ThreadRef
	// SentReceipt is the durable identity of a sent message.
	SentReceipt = mail.Receipt
	// Message is one normalized email, identical in shape across toolkits.
	Message = mail.Message
	// Thread is a conversation's messages, oldest first.
	Thread = mail.Thread
	// SentProbe describes the reconciliation search for a send whose outcome
	// was lost.
	SentProbe = mail.Probe
	// Search is a mailbox query for the search action.
	Search = mail.Search
)

// Toolkits the provider currently speaks. An [Account].Toolkit value is
// always one of these; anything else fails at execution with a definitive
// error.
const (
	ToolkitGmail   = mail.ToolkitGmail
	ToolkitOutlook = mail.ToolkitOutlook
)
