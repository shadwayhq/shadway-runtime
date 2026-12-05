package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Mailbox-send statuses, mirroring the provider's two-phase discipline:
// attempting is written before the backend is asked to send, then promoted to
// sent or rejected once a receipt or a definitive rejection is in hand.
const (
	MailboxAttempting = "attempting"
	MailboxSent       = "sent"
	MailboxRejected   = "rejected"
)

// MailboxMessage is one send record — the mailbox provider's durable
// intent-and-outcome row, keyed by the loop's idempotency key. It holds the
// recipients and subject the crash-recovery probe needs and the thread identity
// the reply bridge correlates on. It carries no body: the backend offers no
// idempotency key, so the channel never reconstructs a payload to re-send.
type MailboxMessage struct {
	IdempotencyKey string
	OrgID          string
	Mode           string
	TaskID         string
	Ref            string
	Action         string
	Status         string
	ErrorCode      string
	MessageID      string
	ThreadID       string
	Recipients     []string
	Subject        string
	AttemptedAt    time.Time
	UpdatedAt      time.Time
}

// NewMailboxMessage is the send intent captured at claim time. A reply already
// knows its thread; a send learns it from the receipt, so ThreadID may be empty
// here and is filled on promotion.
type NewMailboxMessage struct {
	IdempotencyKey string
	OrgID          string
	Mode           string
	TaskID         string
	Ref            string
	Action         string
	MessageID      string
	ThreadID       string
	Recipients     []string
	Subject        string
	AttemptedAt    time.Time
}

// ClaimMailboxMessage inserts the send record when its key is absent and returns
// the surviving row either way, plus whether this call is the one that inserted
// it. The caller whose insert took the row owns the dispatch; a replay (inserted
// false) gets the original record back and re-sends nothing.
func (s *Store) ClaimMailboxMessage(ctx context.Context, n NewMailboxMessage) (MailboxMessage, bool, error) {
	row, err := s.q.ClaimMailboxMessage(ctx, sqlcgen.ClaimMailboxMessageParams{
		IdempotencyKey: n.IdempotencyKey, OrgID: n.OrgID, Mode: n.Mode,
		TaskID: strPtr(n.TaskID), Ref: n.Ref, Action: n.Action,
		MessageID: n.MessageID, ThreadID: n.ThreadID,
		Recipients: nonNilStrings(n.Recipients), Subject: n.Subject,
		AttemptedAt: n.AttemptedAt,
	})
	if err != nil {
		return MailboxMessage{}, false, fmt.Errorf("storage: claim mailbox message %s: %w", n.IdempotencyKey, err)
	}
	msg := MailboxMessage{
		IdempotencyKey: row.IdempotencyKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), Ref: row.Ref, Action: row.Action,
		Status: row.Status, ErrorCode: row.ErrorCode,
		MessageID: row.MessageID, ThreadID: row.ThreadID,
		Recipients: row.Recipients, Subject: row.Subject,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
	return msg, row.Inserted, nil
}

// GetMailboxMessage reads one send record by its idempotency key.
func (s *Store) GetMailboxMessage(ctx context.Context, key string) (MailboxMessage, error) {
	row, err := s.q.GetMailboxMessage(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return MailboxMessage{}, ErrNotFound
	}
	if err != nil {
		return MailboxMessage{}, fmt.Errorf("storage: get mailbox message %s: %w", key, err)
	}
	return mailboxMessageFromRow(row), nil
}

// MailboxMessagePromotion is the mutable outcome written on promotion. The
// recipients and subject captured at claim are never rewritten, so a promotion
// cannot alter what was sent.
type MailboxMessagePromotion struct {
	Status    string
	ErrorCode string
	MessageID string
	ThreadID  string
}

// PutMailboxMessage applies an outcome to an existing record.
func (s *Store) PutMailboxMessage(ctx context.Context, key string, p MailboxMessagePromotion) (MailboxMessage, error) {
	row, err := s.q.PutMailboxMessage(ctx, sqlcgen.PutMailboxMessageParams{
		IdempotencyKey: key, Status: p.Status, ErrorCode: p.ErrorCode,
		MessageID: p.MessageID, ThreadID: p.ThreadID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return MailboxMessage{}, ErrNotFound
	}
	if err != nil {
		return MailboxMessage{}, fmt.Errorf("storage: put mailbox message %s: %w", key, err)
	}
	return mailboxMessageFromRow(row), nil
}

func mailboxMessageFromRow(row sqlcgen.MailboxMessage) MailboxMessage {
	return MailboxMessage{
		IdempotencyKey: row.IdempotencyKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), Ref: row.Ref, Action: row.Action,
		Status: row.Status, ErrorCode: row.ErrorCode,
		MessageID: row.MessageID, ThreadID: row.ThreadID,
		Recipients: row.Recipients, Subject: row.Subject,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
}
