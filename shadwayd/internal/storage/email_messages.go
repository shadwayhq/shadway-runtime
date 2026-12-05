package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Email-send statuses, mirroring the provider's two-phase discipline: attempting
// is written before Resend is asked to send, then promoted to sent or rejected
// once the id or a definitive rejection is in hand.
const (
	EmailAttempting = "attempting"
	EmailSent       = "sent"
	EmailRejected   = "rejected"
)

// EmailMessage is one send record with its sealed body — the Resend provider's
// durable intent-and-outcome row, keyed by the loop's idempotency key. It holds
// the complete canonical request so a replay reconstructs a byte-identical
// payload (Resend dedupes only on an exact match), the sealed body bytes, and the
// identifiers the ingress correlator and the get_delivery ownership check read.
type EmailMessage struct {
	IdempotencyKey    string
	OrgID             string
	Mode              string
	TaskID            string
	Ref               string
	Action            string
	Status            string
	ErrorCode         string
	ProviderMessageID string
	RFCMessageID      string
	FromAddress       string
	FromName          string
	Recipients        []string
	CC                []string
	BCC               []string
	ReplyTo           string
	Subject           string
	RequestHash       string
	BodyCiphertext    []byte
	BodyHTML          bool
	AttemptedAt       time.Time
	UpdatedAt         time.Time
}

// NewEmailMessage is the complete canonical request captured at claim time. The
// provider fills every field; the store seals nothing itself (the body arrives
// already sealed) and writes the row exactly once.
type NewEmailMessage struct {
	IdempotencyKey string
	OrgID          string
	Mode           string
	TaskID         string
	Ref            string
	Action         string
	FromAddress    string
	FromName       string
	Recipients     []string
	CC             []string
	BCC            []string
	ReplyTo        string
	Subject        string
	RequestHash    string
	BodyCiphertext []byte
	BodyHTML       bool
	AttemptedAt    time.Time
}

// ClaimEmailMessage inserts the send record when its key is absent and returns
// the surviving row either way, plus whether this call is the one that inserted
// it. The caller whose insert took the row owns the dispatch; a replay (inserted
// false) gets the original record back and re-sends nothing.
func (s *Store) ClaimEmailMessage(ctx context.Context, n NewEmailMessage) (EmailMessage, bool, error) {
	row, err := s.q.ClaimEmailMessage(ctx, sqlcgen.ClaimEmailMessageParams{
		IdempotencyKey: n.IdempotencyKey, OrgID: n.OrgID, Mode: n.Mode,
		TaskID: strPtr(n.TaskID), Ref: n.Ref, Action: n.Action,
		FromAddress: n.FromAddress, FromName: n.FromName,
		Recipients: nonNilStrings(n.Recipients), Cc: nonNilStrings(n.CC), Bcc: nonNilStrings(n.BCC),
		ReplyTo: n.ReplyTo, Subject: n.Subject, RequestHash: n.RequestHash,
		BodyCiphertext: n.BodyCiphertext, BodyHtml: n.BodyHTML, AttemptedAt: n.AttemptedAt,
	})
	if err != nil {
		return EmailMessage{}, false, fmt.Errorf("storage: claim email message %s: %w", n.IdempotencyKey, err)
	}
	msg := EmailMessage{
		IdempotencyKey: row.IdempotencyKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), Ref: row.Ref, Action: row.Action,
		Status: row.Status, ErrorCode: row.ErrorCode,
		ProviderMessageID: row.ProviderMessageID, RFCMessageID: row.RfcMessageID,
		FromAddress: row.FromAddress, FromName: row.FromName,
		Recipients: row.Recipients, CC: row.Cc, BCC: row.Bcc,
		ReplyTo: row.ReplyTo, Subject: row.Subject, RequestHash: row.RequestHash,
		BodyCiphertext: row.BodyCiphertext, BodyHTML: row.BodyHtml,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
	return msg, row.Inserted, nil
}

// GetEmailMessage reads one send record by its idempotency key.
func (s *Store) GetEmailMessage(ctx context.Context, key string) (EmailMessage, error) {
	row, err := s.q.GetEmailMessage(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailMessage{}, ErrNotFound
	}
	if err != nil {
		return EmailMessage{}, fmt.Errorf("storage: get email message %s: %w", key, err)
	}
	return emailMessageFromRow(row), nil
}

// GetEmailMessageByProviderID resolves a Resend id to its send record — the read
// behind the get_delivery ownership check and delivery-event correlation.
func (s *Store) GetEmailMessageByProviderID(ctx context.Context, providerMessageID string) (EmailMessage, error) {
	row, err := s.q.GetEmailMessageByProviderID(ctx, providerMessageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailMessage{}, ErrNotFound
	}
	if err != nil {
		return EmailMessage{}, fmt.Errorf("storage: get email message by provider id %s: %w", providerMessageID, err)
	}
	return emailMessageFromRow(row), nil
}

// GetEmailMessageByRFCMessageID resolves a canonical RFC Message-ID to the send
// it identifies — the cross-provider reply bridge's lookup.
func (s *Store) GetEmailMessageByRFCMessageID(ctx context.Context, rfcMessageID string) (EmailMessage, error) {
	row, err := s.q.GetEmailMessageByRFCMessageID(ctx, rfcMessageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailMessage{}, ErrNotFound
	}
	if err != nil {
		return EmailMessage{}, fmt.Errorf("storage: get email message by rfc id %s: %w", rfcMessageID, err)
	}
	return emailMessageFromRow(row), nil
}

// EmailMessagePromotion is the mutable outcome written on promotion or
// enrichment. The canonical request and the sealed body are never rewritten, so a
// promotion cannot alter what was sent.
type EmailMessagePromotion struct {
	Status            string
	ErrorCode         string
	ProviderMessageID string
	RFCMessageID      string
}

// PutEmailMessage applies an outcome to an existing record.
func (s *Store) PutEmailMessage(ctx context.Context, key string, p EmailMessagePromotion) (EmailMessage, error) {
	row, err := s.q.PutEmailMessage(ctx, sqlcgen.PutEmailMessageParams{
		IdempotencyKey: key, Status: p.Status, ErrorCode: p.ErrorCode,
		ProviderMessageID: p.ProviderMessageID, RfcMessageID: p.RFCMessageID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return EmailMessage{}, ErrNotFound
	}
	if err != nil {
		return EmailMessage{}, fmt.Errorf("storage: put email message %s: %w", key, err)
	}
	return emailMessageFromRow(row), nil
}

func emailMessageFromRow(row sqlcgen.EmailMessage) EmailMessage {
	return EmailMessage{
		IdempotencyKey: row.IdempotencyKey, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), Ref: row.Ref, Action: row.Action,
		Status: row.Status, ErrorCode: row.ErrorCode,
		ProviderMessageID: row.ProviderMessageID, RFCMessageID: row.RfcMessageID,
		FromAddress: row.FromAddress, FromName: row.FromName,
		Recipients: row.Recipients, CC: row.Cc, BCC: row.Bcc,
		ReplyTo: row.ReplyTo, Subject: row.Subject, RequestHash: row.RequestHash,
		BodyCiphertext: row.BodyCiphertext, BodyHTML: row.BodyHtml,
		AttemptedAt: row.AttemptedAt, UpdatedAt: row.UpdatedAt,
	}
}

// nonNilStrings normalizes a nil slice to an empty one so a text[] column stores
// '{}' rather than NULL — the address lists are never null, only empty.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
