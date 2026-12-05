// Package notify emails people about tasks: an approval that needs them, and,
// if they ask, a task that finished or failed.
//
// Recipients are chosen when the event is written (the storage outbox fans an
// event out to one delivery row per interested person, in the event's
// transaction). This package owns everything after that: the per-person
// preferences API, rendering, looking up each person's verified address, and a
// dispatcher that sends through an injected [Sender] with retries.
package notify

import (
	"context"
	"errors"
)

// Level is how much of one kind of email a person wants.
type Level string

const (
	// LevelMine sends only for tasks the person created.
	LevelMine Level = "mine"
	// LevelAll sends for every task in the workspace.
	LevelAll Level = "all"
	// LevelOff sends nothing.
	LevelOff Level = "off"
)

// Valid reports whether l is a known level.
func (l Level) Valid() bool {
	return l == LevelMine || l == LevelAll || l == LevelOff
}

// Preferences is one person's choice for each kind of email.
type Preferences struct {
	Approvals    Level
	TaskFinished Level
	TaskFailed   Level
	// ApprovalDigest is whether the person also gets a daily digest of the
	// approvals waiting on them. Empty in an update keeps the saved choice.
	ApprovalDigest Digest
}

// Digest is how often a person gets the approval digest.
type Digest string

const (
	// DigestOff sends no digest.
	DigestOff Digest = "off"
	// DigestDaily sends one digest a day while approvals wait on the person.
	DigestDaily Digest = "daily"
)

// DefaultPreferences apply to a person who never saved any. They mirror the
// notification_preferences column defaults and the outbox enqueue's coalesce.
// Approval emails reach everyone because an approval nobody sees stalls the
// task; failures reach the task's creator, who is the one who can act on them.
func DefaultPreferences() Preferences {
	return Preferences{Approvals: LevelAll, TaskFinished: LevelOff, TaskFailed: LevelMine, ApprovalDigest: DigestOff}
}

// Message is one rendered email to one address.
type Message struct {
	To      string
	Subject string
	Text    string
	HTML    string
	// IdempotencyKey lets the provider drop a resend of the same email, which
	// happens when a send succeeds but recording it fails.
	IdempotencyKey string
	// ReplyTo is where a reply goes, when not to the sender.
	ReplyTo string
	// FromName replaces the sender's display name ("Jordan Kim via
	// Shadway"); the address stays the deployment's own.
	FromName string
}

// Sender delivers one email.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// ErrNoEmail means the person has no verified email address to send to.
var ErrNoEmail = errors.New("notify: no verified email address")

// EmailResolver finds a person's verified email address from their identity
// provider user id. It returns ErrNoEmail when there is none.
type EmailResolver interface {
	Email(ctx context.Context, userID string) (string, error)
}
