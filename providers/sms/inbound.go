package sms

import (
	"strings"
	"time"
)

// InboundMessage is one text a person sent to a workspace number, after the
// vendor adapter verified and parsed the delivery. Every field except ID,
// To, and ReceivedAt is sender-controlled and must be treated as untrusted.
type InboundMessage struct {
	// ID is the vendor's message id. It is stable across redeliveries, so it
	// is the dedupe key for the whole inbound path.
	ID string
	// From is the sender's number and To the workspace number it reached.
	From, To string
	// CC lists the other recipients of a group MMS. It is empty for a direct
	// text; a non-empty CC means the thread is not one-to-one.
	CC []string
	// Type is "SMS" or "MMS".
	Type  string
	Body  string
	Parts int64
	Media []Media
	// Keyword is the consent keyword the message consists of, if any. It is
	// classified before any agent sees the message.
	Keyword Keyword
	// ReceivedAt is when the vendor received the message. Deliveries are not
	// ordered, so this, not arrival at our edge, orders a conversation.
	ReceivedAt time.Time
}

// Media is one attachment of an inbound MMS. The URL is the vendor's and
// expires, so the bytes must be copied before it does.
type Media struct {
	URL         string
	ContentType string
	Size        int64
	SHA256      string
}

// DeliveryUpdate is a terminal delivery status for an outbound message.
type DeliveryUpdate struct {
	ID         string
	To         string
	Status     string
	OccurredAt time.Time
}

// Keyword is a carrier-standard consent keyword. The zero value means the
// message is ordinary conversation.
type Keyword string

const (
	KeywordNone  Keyword = ""
	KeywordStop  Keyword = "stop"
	KeywordStart Keyword = "start"
	KeywordHelp  Keyword = "help"
)

// keywords are the CTIA opt-out, opt-in, and help words carriers and Telnyx
// honor. They only count as the entire message, so "please stop calling"
// stays conversation and reaches the agent.
var keywords = map[string]Keyword{
	"stop": KeywordStop, "stopall": KeywordStop, "stop all": KeywordStop,
	"unsubscribe": KeywordStop, "cancel": KeywordStop, "end": KeywordStop, "quit": KeywordStop,
	"start": KeywordStart, "unstop": KeywordStart,
	"help": KeywordHelp,
}

// ClassifyKeyword reports the consent keyword a message body consists of.
func ClassifyKeyword(body string) Keyword {
	normalized := strings.Join(strings.Fields(strings.ToLower(body)), " ")
	return keywords[normalized]
}
