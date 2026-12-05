// Package mail holds the provider's mailbox vocabulary — the value types and
// the Mailer seam — as a leaf both the public package and the vendor backend
// can import. It exists to break a cycle, not to be an API: the root email
// package re-exports every type here as an alias, and consumers only ever see
// those. The Mailer interface is the vendor swap point: today's backend
// implements it in internal/composio; a direct mailbox-API backend implements
// the same five methods and nothing above it changes.
package mail

import (
	"context"
	"errors"
	"io"
	"time"
)

// Toolkit names — the closed set of mailbox families the provider speaks.
const (
	ToolkitGmail   = "gmail"
	ToolkitOutlook = "outlook"
)

// Account identifies one connected mailbox: which toolkit family it belongs
// to ("gmail", "outlook"), the tenant-side user it was connected under, and
// the backend's connection handle. It is identity, not secret material — the
// OAuth tokens live with the backend's vault, never here.
type Account struct {
	Toolkit      string
	UserID       string
	ConnectionID string
}

// Outgoing is one message to send: recipients, subject, and body. HTML marks
// BodyText as HTML rather than plain text.
type Outgoing struct {
	To       []string
	CC       []string
	BCC      []string
	Subject  string
	BodyText string
	HTML     bool
	// Files are attached as they are.
	Files []File
}

// ErrAttachment marks a send that failed while preparing its files, before
// any message was sent: definitive, never effect-unknown.
var ErrAttachment = errors.New("mail: attachment failed")

// File is one file an outgoing message carries.
type File struct {
	Name      string
	MediaType string
	Content   []byte
}

// ThreadRef addresses a conversation. ThreadID is the capability-level
// identity every toolkit has; LastMessageID carries the newest message's id
// for toolkits whose reply primitive is message-addressed rather than
// thread-addressed.
type ThreadRef struct {
	ThreadID      string
	LastMessageID string
}

// Receipt is the durable identity of a sent message.
type Receipt struct {
	MessageID string
	ThreadID  string
}

// Message is one normalized email, identical in shape across toolkits.
// ThreadID is the conversation it belongs to, when the toolkit's response
// carries it ("" otherwise — notably absent from some list shapes).
//
// The RFC 5322 header fields carry cross-provider identity: unlike MessageID
// and ThreadID (which are the toolkit's own opaque handles), RFCMessageID and
// InReplyTo are the same values every mail system sees, so a reply that lands
// in this mailbox can be traced back to a message this platform sent through a
// different provider. Angle brackets are stripped at normalization; the values
// are the bare ids. All three are best-effort — a toolkit response that omits
// the header leaves them empty, and correlation falls back to ThreadID.
type Message struct {
	MessageID string
	ThreadID  string
	From      string
	To        []string
	Subject   string
	BodyText  string
	SentAt    time.Time

	// RFCMessageID is this message's own RFC 5322 Message-ID (brackets stripped).
	RFCMessageID string
	// InReplyTo is the RFC 5322 In-Reply-To id this message replies to — the
	// key that bridges a reply to a send made through another provider.
	InReplyTo string
	// References is the RFC 5322 References ancestry, oldest first: the fallback
	// correlation trail when InReplyTo is absent.
	References []string

	// Attachments lists the message's attachments by identity only. Bytes are
	// fetched on demand with Mailer.FetchAttachment.
	Attachments []Attachment
}

// Attachment is one attachment's identity and declared metadata. SizeBytes
// is what the mailbox reported, zero when it reported nothing.
type Attachment struct {
	AttachmentID string
	Filename     string
	MediaType    string
	SizeBytes    int64
}

// Search is a mailbox query: free text in the toolkit's own query syntax,
// an optional time window, and a result cap. Labels narrows Gmail to the
// listed labels; toolkits without labels ignore it.
type Search struct {
	Query      string
	After      time.Time
	Before     time.Time
	MaxResults int
	Labels     []string
}

// AttachmentContent is one fetched attachment: its declared metadata and a
// reader over its bytes. Callers close Body.
type AttachmentContent struct {
	Filename  string
	MediaType string
	SizeBytes int64
	Body      io.ReadCloser
}

// ErrUnsupported is returned by a toolkit that does not implement an
// operation. The channel reports it as a definitive rejection.
var ErrUnsupported = errors.New("mailbox: operation not supported by this toolkit")

// Thread is a conversation's messages, oldest first.
type Thread struct {
	ThreadID string
	Messages []Message
}

// Probe describes a sent-mail search for reconciliation: "did a message to
// To, about Subject, leave this account inside (After, Before)?" It is
// deliberately heuristic — the honest best available when a send's outcome
// was lost — and its window should be minutes, not days.
type Probe struct {
	To      string
	Subject string
	After   time.Time
	Before  time.Time
}

// Mailer is the vendor seam: the five mailbox operations the provider needs,
// in capability vocabulary. One implementation per toolkit; the divergence
// between toolkit APIs (array vs scalar recipients, message-addressed vs
// thread-addressed replies, poll-vs-push inbound) is absorbed BELOW this
// interface, which is what keeps it stable across a vendor exit.
type Mailer interface {
	// Send dispatches a new message and returns its identity.
	Send(ctx context.Context, acct Account, m Outgoing) (Receipt, error)
	// Reply continues the referenced conversation. Implementations reuse the
	// thread's subject; m.Subject is ignored.
	Reply(ctx context.Context, acct Account, t ThreadRef, m Outgoing) (Receipt, error)
	// ReadThread returns the conversation's messages, oldest first.
	ReadThread(ctx context.Context, acct Account, t ThreadRef) (Thread, error)
	// FindSent looks for a sent message matching the probe; nil means
	// definitively not found.
	FindSent(ctx context.Context, acct Account, p Probe) (*Receipt, error)
	// FetchSent reads one message by id and returns its receipt when it is
	// mail this account sent; nil means the message exists but is not sent
	// mail. Unlike FindSent it is a direct read, consistent the moment the
	// send returns. A toolkit that cannot tell sent mail from a single read
	// returns ErrUnsupported.
	FetchSent(ctx context.Context, acct Account, messageID string) (*Receipt, error)
	// FetchMessage returns one message by its toolkit-level id — the follow-up
	// read for toolkits whose inbound notifications carry only an id.
	FetchMessage(ctx context.Context, acct Account, messageID string) (Message, error)
	// SearchMessages returns the messages matching the search, newest first,
	// at most MaxResults of them.
	SearchMessages(ctx context.Context, acct Account, s Search) ([]Message, error)
	// FetchAttachment returns one attachment's bytes. A toolkit that cannot
	// return attachment bytes returns ErrUnsupported.
	FetchAttachment(ctx context.Context, acct Account, messageID, attachmentID string) (AttachmentContent, error)
}
