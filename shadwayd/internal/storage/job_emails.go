package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Directions and statuses of a job's email (docs/EMAIL.md).
const (
	EmailOut = "out"
	EmailIn  = "in"

	EmailStatusScheduled  = "scheduled"
	EmailStatusSending    = "sending"
	EmailStatusSent       = "sent"
	EmailStatusDelivered  = "delivered"
	EmailStatusReplied    = "replied"
	EmailStatusBounced    = "bounced"
	EmailStatusComplained = "complained"
	EmailStatusFailed     = "failed"
	EmailStatusStopped    = "stopped"
	EmailStatusReceived   = "received"

	EmailSenderMailbox = "mailbox"
	EmailSenderShadway = "shadway"
)

// Reasons an address is on the do-not-email list.
const (
	SuppressAsked   = "asked"
	SuppressBounced = "bounced"
	SuppressAdded   = "added"
)

// EmailAttachment names a file an email carried. The bytes live with the job.
type EmailAttachment struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes"`
}

// JobEmail is one email a job sent or received, as people read it. Body is
// sealed; the caller that wrote it opens it.
type JobEmail struct {
	ID                string
	OrgID             string
	Mode              string
	MandateID         string
	TaskID            string
	OperationID       string
	BatchID           string
	Direction         string
	Action            string
	IdempotencyKey    string
	SenderKind        string
	FromAddress       string
	FromName          string
	Recipients        []string
	Cc                []string
	Subject           string
	BodyCiphertext    []byte
	BodyHTML          bool
	Attachments       []EmailAttachment
	ThreadID          string
	MessageID         string
	ProviderMessageID string
	RFCMessageID      string
	ReplyToEmailID    string
	Status            string
	Error             string
	SendAt            *time.Time
	SentAt            *time.Time
	DeliveredAt       *time.Time
	EditedBy          string
	EditedAt          *time.Time
	StoppedBy         string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// JobEmailSend is what a provider reported for a sent email.
type JobEmailSend struct {
	MessageID         string
	ThreadID          string
	ProviderMessageID string
	RFCMessageID      string
	FromAddress       string
	At                time.Time
}

// InsertJobEmail records an email once per idempotency key. It returns the
// surviving row and whether this call wrote it; a replayed send gets the email
// it already scheduled.
func (s *Store) InsertJobEmail(ctx context.Context, e JobEmail) (JobEmail, bool, error) {
	attachments, err := json.Marshal(nonNilAttachments(e.Attachments))
	if err != nil {
		return JobEmail{}, false, fmt.Errorf("storage: encode email attachments: %w", err)
	}
	var out JobEmail
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.InsertJobEmail(ctx, sqlcgen.InsertJobEmailParams{
			ID: e.ID, OrgID: e.OrgID, Mode: e.Mode, MandateID: e.MandateID, TaskID: strPtrOrNil(e.TaskID),
			OperationID: e.OperationID, BatchID: e.BatchID, Direction: e.Direction, Action: e.Action,
			IdempotencyKey: e.IdempotencyKey, SenderKind: e.SenderKind, FromAddress: e.FromAddress,
			FromName: e.FromName, Recipients: nonNilStrings(e.Recipients), Cc: nonNilStrings(e.Cc),
			Subject: e.Subject, BodyCiphertext: e.BodyCiphertext, BodyHtml: e.BodyHTML,
			Attachments: attachments, ThreadID: e.ThreadID, MessageID: e.MessageID,
			ProviderMessageID: e.ProviderMessageID, RfcMessageID: e.RFCMessageID,
			ReplyToEmailID: strPtrOrNil(e.ReplyToEmailID), Status: e.Status, SendAt: e.SendAt, SentAt: e.SentAt,
		})
		if err != nil {
			return fmt.Errorf("storage: insert job email: %w", err)
		}
		out = jobEmailFromRow(row)
		if out.ID != e.ID {
			return nil
		}
		return s.appendEmailEvent(ctx, q, out)
	})
	return out, err == nil && out.ID == e.ID, err
}

// GetJobEmail reads one email in a workspace.
func (s *Store) GetJobEmail(ctx context.Context, orgID, mode, id string) (JobEmail, error) {
	row, err := s.q.GetJobEmail(ctx, sqlcgen.GetJobEmailParams{OrgID: orgID, Mode: mode, ID: id})
	return jobEmailResult(row, err, "get job email")
}

// GetJobEmailByID reads one email by id alone, for the runtime's own drivers.
func (s *Store) GetJobEmailByID(ctx context.Context, id string) (JobEmail, error) {
	row, err := s.q.GetJobEmailByID(ctx, id)
	return jobEmailResult(row, err, "get job email")
}

// GetJobEmailByKey reads the email a send's idempotency key scheduled.
func (s *Store) GetJobEmailByKey(ctx context.Context, key string) (JobEmail, error) {
	row, err := s.q.GetJobEmailByKey(ctx, key)
	return jobEmailResult(row, err, "get job email by key")
}

// GetJobEmailByProviderID reads the email a delivery event reports.
func (s *Store) GetJobEmailByProviderID(ctx context.Context, providerID string) (JobEmail, error) {
	row, err := s.q.GetJobEmailByProviderID(ctx, providerID)
	return jobEmailResult(row, err, "get job email by provider id")
}

// ListMandateEmails pages a job's emails oldest first, after (afterAt, afterID).
func (s *Store) ListMandateEmails(ctx context.Context, orgID, mode, mandateID string, afterAt time.Time, afterID string, limit int) ([]JobEmail, error) {
	rows, err := s.q.ListMandateEmails(ctx, sqlcgen.ListMandateEmailsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, AfterAt: afterAt, AfterID: afterID, Limit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list job emails: %w", err)
	}
	return jobEmailsFromRows(rows), nil
}

// ListBatchEmails reads every email in a batch, in the order they leave.
func (s *Store) ListBatchEmails(ctx context.Context, orgID, mode, batchID string) ([]JobEmail, error) {
	rows, err := s.q.ListBatchEmails(ctx, sqlcgen.ListBatchEmailsParams{OrgID: orgID, Mode: mode, BatchID: batchID})
	if err != nil {
		return nil, fmt.Errorf("storage: list batch emails: %w", err)
	}
	return jobEmailsFromRows(rows), nil
}

// ListThreadEmails reads one conversation in a job.
func (s *Store) ListThreadEmails(ctx context.Context, orgID, mode, mandateID, threadID string) ([]JobEmail, error) {
	rows, err := s.q.ListThreadEmails(ctx, sqlcgen.ListThreadEmailsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, ThreadID: threadID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list thread emails: %w", err)
	}
	return jobEmailsFromRows(rows), nil
}

// OpenBatchFor returns the batch a new email from the task with this subject
// joins, or "" when it starts none. A second email puts the first into the
// batch it opened.
func (s *Store) OpenBatchFor(ctx context.Context, orgID, mode, taskID, subject string, since time.Time) (string, error) {
	id, err := s.q.OpenBatchFor(ctx, sqlcgen.OpenBatchForParams{
		OrgID: orgID, Mode: mode, TaskID: &taskID, Subject: subject, CreatedAt: since,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("storage: open email batch: %w", err)
	}
	if err := s.q.SetBatch(ctx, sqlcgen.SetBatchParams{ID: id, BatchID: id}); err != nil {
		return "", fmt.Errorf("storage: set email batch: %w", err)
	}
	return id, nil
}

// LatestSendAt is when the address's latest scheduled or sent email leaves,
// or the zero time when it has none.
func (s *Store) LatestSendAt(ctx context.Context, orgID, mode, address string) (time.Time, error) {
	at, err := s.q.LatestSendAt(ctx, sqlcgen.LatestSendAtParams{OrgID: orgID, Mode: mode, Lower: address})
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: latest email send: %w", err)
	}
	return at, nil
}

// CountSendsBetween counts the address's emails leaving in [from, to).
func (s *Store) CountSendsBetween(ctx context.Context, orgID, mode, address string, from, to time.Time) (int, error) {
	n, err := s.q.CountSendsBetween(ctx, sqlcgen.CountSendsBetweenParams{
		OrgID: orgID, Mode: mode, Lower: address, SendAt: &from, SendAt_2: &to,
	})
	if err != nil {
		return 0, fmt.Errorf("storage: count email sends: %w", err)
	}
	return int(n), nil
}

// EditJobEmail replaces a scheduled email's subject and sealed body.
// ErrNotFound means it is not scheduled anymore.
func (s *Store) EditJobEmail(ctx context.Context, orgID, mode, id, subject string, body []byte, actorID string) (JobEmail, error) {
	return s.changeJobEmail(ctx, "edit job email", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.EditJobEmail(ctx, sqlcgen.EditJobEmailParams{
			OrgID: orgID, Mode: mode, ID: id, Subject: subject, BodyCiphertext: body, EditedBy: strPtrOrNil(actorID),
		})
	})
}

// StopJobEmail stops a scheduled email. ErrNotFound means it is not
// scheduled anymore.
func (s *Store) StopJobEmail(ctx context.Context, orgID, mode, id, actorID string) (JobEmail, error) {
	return s.changeJobEmail(ctx, "stop job email", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.StopJobEmail(ctx, sqlcgen.StopJobEmailParams{OrgID: orgID, Mode: mode, ID: id, StoppedBy: strPtrOrNil(actorID)})
	})
}

// StopBatchEmails stops every email in the batch that has not left yet.
func (s *Store) StopBatchEmails(ctx context.Context, orgID, mode, batchID, actorID string) ([]JobEmail, error) {
	var out []JobEmail
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.StopBatchEmails(ctx, sqlcgen.StopBatchEmailsParams{
			OrgID: orgID, Mode: mode, BatchID: batchID, StoppedBy: strPtrOrNil(actorID),
		})
		if err != nil {
			return fmt.Errorf("storage: stop batch emails: %w", err)
		}
		out = jobEmailsFromRows(rows)
		for _, e := range out {
			if err := s.appendEmailEvent(ctx, q, e); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// ClaimJobEmailSend moves a scheduled email to sending. ErrNotFound means it
// was stopped or already settled.
func (s *Store) ClaimJobEmailSend(ctx context.Context, id string) (JobEmail, error) {
	return s.changeJobEmail(ctx, "claim job email send", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.ClaimJobEmailSend(ctx, id)
	})
}

// RescheduleJobEmail moves when a scheduled email leaves.
func (s *Store) RescheduleJobEmail(ctx context.Context, id string, at time.Time) error {
	if err := s.q.RescheduleJobEmail(ctx, sqlcgen.RescheduleJobEmailParams{ID: id, SendAt: &at}); err != nil {
		return fmt.Errorf("storage: reschedule job email: %w", err)
	}
	return nil
}

// MarkJobEmailSent records what the provider reported for a sent email.
func (s *Store) MarkJobEmailSent(ctx context.Context, id string, sent JobEmailSend) (JobEmail, error) {
	return s.changeJobEmail(ctx, "mark job email sent", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.MarkJobEmailSent(ctx, sqlcgen.MarkJobEmailSentParams{
			ID: id, MessageID: sent.MessageID, ThreadID: sent.ThreadID, ProviderMessageID: sent.ProviderMessageID,
			RfcMessageID: sent.RFCMessageID, FromAddress: sent.FromAddress, SentAt: &sent.At,
		})
	})
}

// MarkJobEmailFailed records that an email could not be sent.
func (s *Store) MarkJobEmailFailed(ctx context.Context, id, reason string) (JobEmail, error) {
	return s.changeJobEmail(ctx, "mark job email failed", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.MarkJobEmailFailed(ctx, sqlcgen.MarkJobEmailFailedParams{ID: id, Error: truncate(reason, 1000)})
	})
}

// AdvanceJobEmailStatus records what happened to a sent email: delivered,
// replied, bounced or complained. ErrNotFound means the change does not
// apply (a delivery after a reply, or an email that never left).
func (s *Store) AdvanceJobEmailStatus(ctx context.Context, id, status string, at time.Time, reason string) (JobEmail, error) {
	return s.changeJobEmail(ctx, "advance job email", func(q *sqlcgen.Queries) (sqlcgen.JobEmail, error) {
		return q.AdvanceJobEmailStatus(ctx, sqlcgen.AdvanceJobEmailStatusParams{
			Status: status, At: at, Error: truncate(reason, 1000), ID: id,
		})
	})
}

// LatestOutboundOnThread is the email a reply on the thread answers.
func (s *Store) LatestOutboundOnThread(ctx context.Context, orgID, mode, threadID string) (JobEmail, error) {
	row, err := s.q.LatestOutboundOnThread(ctx, sqlcgen.LatestOutboundOnThreadParams{OrgID: orgID, Mode: mode, ThreadID: threadID})
	return jobEmailResult(row, err, "latest email on thread")
}

// OutboundAnsweredBy is the newest email whose Message-ID is among ids, the
// ones a reply says it answers.
func (s *Store) OutboundAnsweredBy(ctx context.Context, orgID, mode string, ids []string) (JobEmail, error) {
	row, err := s.q.OutboundAnsweredBy(ctx, sqlcgen.OutboundAnsweredByParams{OrgID: orgID, Mode: mode, Ids: ids})
	return jobEmailResult(row, err, "email a reply answers")
}

// LatestOutboundTo is the newest email the address sent to recipient since a
// time, the one a bounce notice reports.
func (s *Store) LatestOutboundTo(ctx context.Context, orgID, mode, from, recipient string, since time.Time) (JobEmail, error) {
	row, err := s.q.LatestOutboundTo(ctx, sqlcgen.LatestOutboundToParams{
		OrgID: orgID, Mode: mode, Lower: from, Column4: recipient, SentAt: &since,
	})
	return jobEmailResult(row, err, "latest email to recipient")
}

// SenderStat counts one sending address's emails.
type SenderStat struct {
	Address string
	Sent    int
	Bounced int
	Replied int
	Today   int
}

// SenderStats counts each sending address's emails since a time, and today's
// from the start of today.
func (s *Store) SenderStats(ctx context.Context, orgID, mode string, since, today time.Time) ([]SenderStat, error) {
	rows, err := s.q.SenderStats(ctx, sqlcgen.SenderStatsParams{OrgID: orgID, Mode: mode, CreatedAt: since, Today: today})
	if err != nil {
		return nil, fmt.Errorf("storage: email sender stats: %w", err)
	}
	out := make([]SenderStat, 0, len(rows))
	for _, r := range rows {
		out = append(out, SenderStat{
			Address: r.Address, Sent: int(r.Sent), Bounced: int(r.Bounced), Replied: int(r.Replied), Today: int(r.Today),
		})
	}
	return out, nil
}

// DeliveryStat counts a workspace's emails over a window.
type DeliveryStat struct {
	Sent         int
	Delivered    int
	Bounced      int
	BouncedFixed int
	Complained   int
}

// DeliveryStats counts a workspace's emails since a time.
func (s *Store) DeliveryStats(ctx context.Context, orgID, mode string, since time.Time) (DeliveryStat, error) {
	r, err := s.q.DeliveryStats(ctx, sqlcgen.DeliveryStatsParams{OrgID: orgID, Mode: mode, CreatedAt: since})
	if err != nil {
		return DeliveryStat{}, fmt.Errorf("storage: email delivery stats: %w", err)
	}
	return DeliveryStat{
		Sent: int(r.Sent), Delivered: int(r.Delivered), Bounced: int(r.Bounced),
		BouncedFixed: int(r.BouncedFixed), Complained: int(r.Complained),
	}, nil
}

// EmailSettings is how every email in a workspace works. A workspace that
// never changed them reads DefaultEmailSettings.
type EmailSettings struct {
	HoldSeconds int
	// HoursStart and HoursEnd bound when an email may leave, in minutes from
	// midnight in the recipient's time zone.
	HoursStart int
	HoursEnd   int
	// Weekdays is a bitmask of the days emails leave, bit 0 = Sunday.
	Weekdays   int
	DailyLimit int
	Audience   string
	// AILine ends emails to people outside the workspace with a line saying
	// Shadway, an AI assistant, wrote and sent them.
	AILine    bool
	UpdatedAt *time.Time
	UpdatedBy string
}

// Who a workspace lets its jobs email.
const (
	EmailAudienceAnyone = "anyone"
	EmailAudienceKnown  = "known"
)

// DefaultEmailSettings holds each email 30 seconds, sends 8 AM to 6 PM Monday
// to Friday in the recipient's time, stays at 1,500 a day per address, and
// says an AI wrote it.
var DefaultEmailSettings = EmailSettings{
	HoldSeconds: 30, HoursStart: 8 * 60, HoursEnd: 18 * 60, Weekdays: 0b0111110,
	DailyLimit: 1500, Audience: EmailAudienceAnyone, AILine: true,
}

// GetEmailSettings reads a workspace's email settings, or the defaults.
func (s *Store) GetEmailSettings(ctx context.Context, orgID, mode string) (EmailSettings, error) {
	row, err := s.q.GetEmailSettings(ctx, sqlcgen.GetEmailSettingsParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return DefaultEmailSettings, nil
	}
	if err != nil {
		return EmailSettings{}, fmt.Errorf("storage: get email settings: %w", err)
	}
	return emailSettingsFromRow(row), nil
}

// PutEmailSettings replaces a workspace's email settings.
func (s *Store) PutEmailSettings(ctx context.Context, orgID, mode, actorID string, e EmailSettings) (EmailSettings, error) {
	row, err := s.q.UpsertEmailSettings(ctx, sqlcgen.UpsertEmailSettingsParams{
		OrgID: orgID, Mode: mode, HoldSeconds: int16(e.HoldSeconds), HoursStart: int16(e.HoursStart),
		HoursEnd: int16(e.HoursEnd), Weekdays: int16(e.Weekdays), DailyLimit: int32(e.DailyLimit),
		Audience: e.Audience, AiLine: e.AILine, UpdatedBy: strPtrOrNil(actorID),
	})
	if err != nil {
		return EmailSettings{}, fmt.Errorf("storage: put email settings: %w", err)
	}
	return emailSettingsFromRow(row), nil
}

// EmailSuppression is one address on the do-not-email list.
type EmailSuppression struct {
	Address       string
	Reason        string
	AddedBy       string
	SourceEmailID string
	CreatedAt     time.Time
}

// ListEmailSuppressions reads the workspace's do-not-email list, newest first.
func (s *Store) ListEmailSuppressions(ctx context.Context, orgID, mode string) ([]EmailSuppression, error) {
	rows, err := s.q.ListEmailSuppressions(ctx, sqlcgen.ListEmailSuppressionsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list email suppressions: %w", err)
	}
	out := make([]EmailSuppression, 0, len(rows))
	for _, r := range rows {
		out = append(out, suppressionFromRow(r))
	}
	return out, nil
}

// SuppressedAmong returns which of the lower-cased addresses are on the list.
func (s *Store) SuppressedAmong(ctx context.Context, orgID, mode string, addresses []string) ([]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	out, err := s.q.SuppressedAmong(ctx, sqlcgen.SuppressedAmongParams{OrgID: orgID, Mode: mode, Addresses: addresses})
	if err != nil {
		return nil, fmt.Errorf("storage: check email suppressions: %w", err)
	}
	return out, nil
}

// AddEmailSuppression puts an address on the list. An address already on it
// keeps its first reason.
func (s *Store) AddEmailSuppression(ctx context.Context, orgID, mode string, e EmailSuppression) (EmailSuppression, error) {
	row, err := s.q.AddEmailSuppression(ctx, sqlcgen.AddEmailSuppressionParams{
		OrgID: orgID, Mode: mode, Address: e.Address, Reason: e.Reason,
		AddedBy: strPtrOrNil(e.AddedBy), SourceEmailID: strPtrOrNil(e.SourceEmailID),
	})
	if err != nil {
		return EmailSuppression{}, fmt.Errorf("storage: add email suppression: %w", err)
	}
	return suppressionFromRow(row), nil
}

// RemoveEmailSuppression takes an address off the list. ErrNotFound means it
// was not on it.
func (s *Store) RemoveEmailSuppression(ctx context.Context, orgID, mode, address string) error {
	n, err := s.q.RemoveEmailSuppression(ctx, sqlcgen.RemoveEmailSuppressionParams{OrgID: orgID, Mode: mode, Address: address})
	if err != nil {
		return fmt.Errorf("storage: remove email suppression: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PersonSignature is the lines under a person's name in their emails.
type PersonSignature struct {
	ActorID   string
	Title     string
	Phone     string
	UpdatedAt *time.Time
}

// GetPersonSignature reads a person's signature, empty when they set none.
func (s *Store) GetPersonSignature(ctx context.Context, actorID string) (PersonSignature, error) {
	row, err := s.q.GetPersonSignature(ctx, actorID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PersonSignature{ActorID: actorID}, nil
	}
	if err != nil {
		return PersonSignature{}, fmt.Errorf("storage: get signature: %w", err)
	}
	updated := row.UpdatedAt
	return PersonSignature{ActorID: row.ActorID, Title: row.Title, Phone: row.Phone, UpdatedAt: &updated}, nil
}

// PutPersonSignature replaces a person's signature.
func (s *Store) PutPersonSignature(ctx context.Context, orgID string, p PersonSignature) (PersonSignature, error) {
	row, err := s.q.UpsertPersonSignature(ctx, sqlcgen.UpsertPersonSignatureParams{
		ActorID: p.ActorID, OrgID: orgID, Title: p.Title, Phone: p.Phone,
	})
	if err != nil {
		return PersonSignature{}, fmt.Errorf("storage: put signature: %w", err)
	}
	updated := row.UpdatedAt
	return PersonSignature{ActorID: row.ActorID, Title: row.Title, Phone: row.Phone, UpdatedAt: &updated}, nil
}

// CountPersonSignatures counts the people in a workspace with a signature.
func (s *Store) CountPersonSignatures(ctx context.Context, orgID string) (int, error) {
	n, err := s.q.CountPersonSignatures(ctx, orgID)
	if err != nil {
		return 0, fmt.Errorf("storage: count signatures: %w", err)
	}
	return int(n), nil
}

// changeJobEmail runs one email update with its public event in a single
// transaction. No row matched means the change no longer applies.
func (s *Store) changeJobEmail(ctx context.Context, what string, update func(*sqlcgen.Queries) (sqlcgen.JobEmail, error)) (JobEmail, error) {
	var out JobEmail
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := update(q)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: %s: %w", what, err)
		}
		out = jobEmailFromRow(row)
		return s.appendEmailEvent(ctx, q, out)
	})
	return out, err
}

// EmailEventData is the public payload of an email.updated event: what the
// job page needs to place the email without reading it again. It never
// carries the body.
type EmailEventData struct {
	ID          string     `json:"id"`
	MandateID   string     `json:"mandate_id"`
	BatchID     string     `json:"batch_id,omitempty"`
	Direction   string     `json:"direction"`
	Status      string     `json:"status"`
	From        string     `json:"from"`
	To          []string   `json:"to"`
	Subject     string     `json:"subject"`
	ThreadID    string     `json:"thread_id,omitempty"`
	SendAt      *time.Time `json:"send_at,omitempty"`
	SentAt      *time.Time `json:"sent_at,omitempty"`
	Error       string     `json:"error,omitempty"`
	ReplyToID   string     `json:"reply_to_email_id,omitempty"`
	OperationID string     `json:"operation_id,omitempty"`
}

func (s *Store) appendEmailEvent(ctx context.Context, q *sqlcgen.Queries, e JobEmail) error {
	data, err := json.Marshal(map[string]any{"email": EmailEventData{
		ID: e.ID, MandateID: e.MandateID, BatchID: e.BatchID, Direction: e.Direction, Status: e.Status,
		From: e.FromAddress, To: e.Recipients, Subject: e.Subject, ThreadID: e.ThreadID,
		SendAt: e.SendAt, SentAt: e.SentAt, Error: e.Error, ReplyToID: e.ReplyToEmailID, OperationID: e.OperationID,
	}})
	if err != nil {
		return fmt.Errorf("storage: encode email event: %w", err)
	}
	if err := s.checkDurable(ctx, "event", data); err != nil {
		return err
	}
	// Every change to the row is its own source change: the update time tells
	// two edits of the same status apart.
	key := "email:" + e.ID + ":" + e.Status + ":" + strconv.FormatInt(e.UpdatedAt.UnixNano(), 10)
	_, err = appendEvent(ctx, q, outbox.Event{
		OrgID: e.OrgID, Mode: e.Mode, MandateID: e.MandateID, Type: outbox.TypeEmailUpdated,
		Data: data, OccurredAt: e.UpdatedAt, DedupeKey: key,
	})
	return err
}

func jobEmailResult(row sqlcgen.JobEmail, err error, what string) (JobEmail, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return JobEmail{}, ErrNotFound
	}
	if err != nil {
		return JobEmail{}, fmt.Errorf("storage: %s: %w", what, err)
	}
	return jobEmailFromRow(row), nil
}

func jobEmailsFromRows(rows []sqlcgen.JobEmail) []JobEmail {
	out := make([]JobEmail, 0, len(rows))
	for _, r := range rows {
		out = append(out, jobEmailFromRow(r))
	}
	return out
}

func jobEmailFromRow(r sqlcgen.JobEmail) JobEmail {
	var attachments []EmailAttachment
	// A malformed list reads as none: it only names files, so losing it hides a
	// label, never a send.
	_ = json.Unmarshal(r.Attachments, &attachments)
	return JobEmail{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, MandateID: r.MandateID, TaskID: derefStr(r.TaskID),
		OperationID: r.OperationID, BatchID: r.BatchID, Direction: r.Direction, Action: r.Action,
		IdempotencyKey: r.IdempotencyKey, SenderKind: r.SenderKind, FromAddress: r.FromAddress,
		FromName: r.FromName, Recipients: r.Recipients, Cc: r.Cc, Subject: r.Subject,
		BodyCiphertext: r.BodyCiphertext, BodyHTML: r.BodyHtml, Attachments: attachments,
		ThreadID: r.ThreadID, MessageID: r.MessageID, ProviderMessageID: r.ProviderMessageID,
		RFCMessageID: r.RfcMessageID, ReplyToEmailID: derefStr(r.ReplyToEmailID), Status: r.Status,
		Error: r.Error, SendAt: r.SendAt, SentAt: r.SentAt, DeliveredAt: r.DeliveredAt,
		EditedBy: derefStr(r.EditedBy), EditedAt: r.EditedAt, StoppedBy: derefStr(r.StoppedBy),
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func emailSettingsFromRow(r sqlcgen.EmailSetting) EmailSettings {
	updated := r.UpdatedAt
	return EmailSettings{
		HoldSeconds: int(r.HoldSeconds), HoursStart: int(r.HoursStart), HoursEnd: int(r.HoursEnd),
		Weekdays: int(r.Weekdays), DailyLimit: int(r.DailyLimit), Audience: r.Audience, AILine: r.AiLine,
		UpdatedAt: &updated, UpdatedBy: derefStr(r.UpdatedBy),
	}
}

func suppressionFromRow(r sqlcgen.EmailSuppression) EmailSuppression {
	return EmailSuppression{
		Address: r.Address, Reason: r.Reason, AddedBy: derefStr(r.AddedBy),
		SourceEmailID: derefStr(r.SourceEmailID), CreatedAt: r.CreatedAt,
	}
}

func nonNilAttachments(a []EmailAttachment) []EmailAttachment {
	if a == nil {
		return []EmailAttachment{}
	}
	return a
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ActorTimeZone is the IANA time zone a person's browser reported, or ""
// when Shadway never learned one.
func (s *Store) ActorTimeZone(ctx context.Context, actorID, orgID string) (string, error) {
	tz, err := s.q.ActorTimeZone(ctx, sqlcgen.ActorTimeZoneParams{ActorID: actorID, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("storage: actor time zone: %w", err)
	}
	return tz, nil
}

// CountWorkspacePeople counts the people in a workspace.
func (s *Store) CountWorkspacePeople(ctx context.Context, orgID, mode string) (int, error) {
	n, err := s.q.CountWorkspacePeople(ctx, sqlcgen.CountWorkspacePeopleParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return 0, fmt.Errorf("storage: count people: %w", err)
	}
	return int(n), nil
}

// ApprovedEmailDecision reads the decision a person recorded when they
// approved the email the loop's key sent, or nil when no rule held it.
func (s *Store) ApprovedEmailDecision(ctx context.Context, executionKey string) ([]byte, error) {
	raw, err := s.q.ApprovedEmailDecision(ctx, executionKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: approved email decision: %w", err)
	}
	return raw, nil
}

// EmailedBefore returns which of the lower-cased addresses the workspace has
// emailed or heard from before.
func (s *Store) EmailedBefore(ctx context.Context, orgID, mode string, addresses []string) ([]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	out, err := s.q.EmailedBefore(ctx, sqlcgen.EmailedBeforeParams{OrgID: orgID, Mode: mode, Addresses: addresses})
	if err != nil {
		return nil, fmt.Errorf("storage: emailed before: %w", err)
	}
	return out, nil
}

// OperationApprovalDecision reads the decision a person recorded on an
// operation's approval, or nil when none was answered.
func (s *Store) OperationApprovalDecision(ctx context.Context, operationID string) ([]byte, error) {
	raw, err := s.q.OperationApprovalDecision(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: operation approval decision: %w", err)
	}
	return raw, nil
}
