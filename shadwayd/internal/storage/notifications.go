package storage

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Notification kinds, matching notification_deliveries.kind.
const (
	NotificationApproval     = "approval"
	NotificationTaskFinished = "task_finished"
	NotificationTaskFailed   = "task_failed"
	// NotificationInboundMessage is an inbound text no job handled.
	NotificationInboundMessage = "inbound_message"
	// NotificationDecisionOutside puts a job's question to someone outside
	// the workspace. Its UserID is "email:<address>".
	NotificationDecisionOutside = "decision_outside"
)

// Notification delivery statuses, matching notification_deliveries.status.
const (
	NotificationPending = "pending"
	NotificationSent    = "sent"
	NotificationFailed  = "failed"
	NotificationSkipped = "skipped"
)

// NotificationPreferences is one person's stored choice for each kind: "mine",
// "all" or "off".
type NotificationPreferences struct {
	Approvals    string
	TaskFinished string
	TaskFailed   string
	// ApprovalDigest is "daily" or "off"; empty stores "off".
	ApprovalDigest string
	UpdatedAt      time.Time
}

// NotificationDelivery is one leased email to one person, joined with the
// event, task and workspace it describes.
type NotificationDelivery struct {
	ID        string
	OrgID     string
	OrgName   string
	EventID   string
	UserID    string
	Kind      string
	Attempts  int
	MandateID string
	Objective string
	// EventData is the event's public payload, shaped by its producer.
	EventData json.RawMessage
	// ApprovalStatus is the approval's current status for an approval email,
	// and empty for every other kind.
	ApprovalStatus string
	// StarterUser is the sign-in id of the person who started the job, whose
	// name an outside question is sent under.
	StarterUser string
	// Attention is set for an inbound-message email instead of an event.
	Attention *AttentionNotice
}

// AttentionNotice is what an attention email shows: the item's state and the
// latest message that raised it.
type AttentionNotice struct {
	ItemID, Status, Summary          string
	MessageCount                     int
	ContactAddress, WorkspaceAddress string
	MessageBody                      string
	MessageWithheld                  bool
}

// NotificationPreferences returns the person's stored preferences, or
// ErrNotFound when they never saved any.
func (s *Store) NotificationPreferences(ctx context.Context, orgID, userID string) (NotificationPreferences, error) {
	row, err := s.q.GetNotificationPreferences(ctx, sqlcgen.GetNotificationPreferencesParams{OrgID: orgID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationPreferences{}, ErrNotFound
	}
	if err != nil {
		return NotificationPreferences{}, fmt.Errorf("storage: get notification preferences: %w", err)
	}
	return NotificationPreferences{Approvals: row.Approvals, TaskFinished: row.TaskFinished, TaskFailed: row.TaskFailed, ApprovalDigest: row.ApprovalDigest, UpdatedAt: row.UpdatedAt}, nil
}

// PutNotificationPreferences replaces the person's preferences. The caller
// validates the levels; the table's check constraints are the backstop.
func (s *Store) PutNotificationPreferences(ctx context.Context, orgID, userID string, p NotificationPreferences) (NotificationPreferences, error) {
	digest := p.ApprovalDigest
	if digest == "" {
		digest = "off"
	}
	row, err := s.q.PutNotificationPreferences(ctx, sqlcgen.PutNotificationPreferencesParams{
		OrgID: orgID, UserID: userID, Approvals: p.Approvals, TaskFinished: p.TaskFinished, TaskFailed: p.TaskFailed,
		ApprovalDigest: digest,
	})
	if err != nil {
		return NotificationPreferences{}, fmt.Errorf("storage: put notification preferences: %w", err)
	}
	return NotificationPreferences{Approvals: row.Approvals, TaskFinished: row.TaskFinished, TaskFailed: row.TaskFailed, ApprovalDigest: row.ApprovalDigest, UpdatedAt: row.UpdatedAt}, nil
}

// ReserveNotificationTest records a test email at now unless the person sent
// one within interval. It reports false when they are rate limited.
func (s *Store) ReserveNotificationTest(ctx context.Context, orgID, userID string, now time.Time, interval time.Duration) (bool, error) {
	n, err := s.q.ReserveNotificationTest(ctx, sqlcgen.ReserveNotificationTestParams{
		OrgID: orgID, UserID: userID, Now: now, Cutoff: now.Add(-interval),
	})
	if err != nil {
		return false, fmt.Errorf("storage: reserve notification test: %w", err)
	}
	return n == 1, nil
}

// ClaimNotificationDelivery leases one due delivery until leaseUntil. It
// returns ErrNotFound when nothing is due.
func (s *Store) ClaimNotificationDelivery(ctx context.Context, token string, now, leaseUntil time.Time) (NotificationDelivery, error) {
	row, err := s.q.ClaimNotificationDelivery(ctx, sqlcgen.ClaimNotificationDeliveryParams{Now: now, LeaseToken: token, LeaseUntil: leaseUntil})
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationDelivery{}, ErrNotFound
	}
	if err != nil {
		return NotificationDelivery{}, fmt.Errorf("storage: claim notification delivery: %w", err)
	}
	d := NotificationDelivery{
		ID: row.ID, OrgID: row.OrgID, OrgName: row.OrgName, EventID: derefStr(row.EventID), UserID: row.UserID,
		Kind: row.Kind, Attempts: int(row.Attempts), MandateID: derefStr(row.MandateID),
		Objective: derefStr(row.Objective), EventData: row.Data, ApprovalStatus: derefStr(row.ApprovalStatus),
		StarterUser: derefStr(row.StarterUser),
	}
	if row.AttentionItemID != nil {
		d.Attention = &AttentionNotice{
			ItemID: *row.AttentionItemID, Status: derefStr(row.AttentionStatus), Summary: derefStr(row.AttentionSummary),
			ContactAddress: derefStr(row.ContactAddress), WorkspaceAddress: derefStr(row.WorkspaceAddress),
			MessageBody: derefStr(row.MessageBody),
		}
		if row.AttentionMessageCount != nil {
			d.Attention.MessageCount = int(*row.AttentionMessageCount)
		}
		if row.MessageWithheld != nil {
			d.Attention.MessageWithheld = *row.MessageWithheld
		}
	}
	return d, nil
}

// NotificationOutcome is how one attempt ended. Status NotificationPending
// with a NextAttemptAt schedules a retry.
type NotificationOutcome struct {
	Status        string
	Detail        string
	NextAttemptAt *time.Time
}

// SettleNotificationDelivery records an attempt's outcome under the lease that
// claimed it. It returns ErrNotFound when the lease was lost.
func (s *Store) SettleNotificationDelivery(ctx context.Context, id, token string, outcome NotificationOutcome, now time.Time) error {
	var detail *string
	if outcome.Detail != "" {
		detail = &outcome.Detail
	}
	n, err := s.q.SettleNotificationDelivery(ctx, sqlcgen.SettleNotificationDeliveryParams{
		Status: outcome.Status, LastError: detail, Now: now, NextAttemptAt: outcome.NextAttemptAt,
		ID: id, LeaseToken: token,
	})
	if err != nil {
		return fmt.Errorf("storage: settle notification delivery %s: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// enqueueNotifications fans a just-inserted event out to the people who asked
// to hear about it. It runs inside appendEvent's transaction, so an email is
// queued exactly when its event commits. Test-mode tasks are developer
// iterations, not work anyone waits on, so they never email.
func enqueueNotifications(ctx context.Context, q *sqlcgen.Queries, eventID string, ev outbox.Event) error {
	if ev.Mode != "live" {
		return nil
	}
	kind := notificationKind(ev)
	if kind == "" {
		return nil
	}
	if kind == NotificationApproval {
		// A question for someone outside the workspace goes to them alone.
		if to := outsideRecipient(ev); to != "" {
			if err := q.EnqueueOutsideDelivery(ctx, sqlcgen.EnqueueOutsideDeliveryParams{
				ID: outsideDeliveryID(eventID, to), OrgID: ev.OrgID, EventID: &eventID, UserID: "email:" + to,
			}); err != nil {
				return fmt.Errorf("storage: enqueue outside question for %s: %w", eventID, err)
			}
			return nil
		}
		// A routed approval goes to its assignee alone; the backup is mailed
		// when it escalates.
		routed, err := enqueueRoutedApproval(ctx, q, eventID, ev)
		if err != nil || routed {
			return err
		}
	}
	if err := q.EnqueueNotificationDeliveries(ctx, sqlcgen.EnqueueNotificationDeliveriesParams{
		EventID: eventID, Kind: kind, MandateID: ev.MandateID, OrgID: ev.OrgID,
		OwnerOnly: kind == NotificationApproval && isDecisionEvent(ev),
	}); err != nil {
		return fmt.Errorf("storage: enqueue notifications for %s: %w", eventID, err)
	}
	return nil
}

// outsideRecipient is the address a question event puts its question to when
// it is for someone outside the workspace, or "".
func outsideRecipient(ev outbox.Event) string {
	var data struct {
		Approval struct {
			Kind   string `json:"kind"`
			Prompt *struct {
				To *struct {
					Email string `json:"email"`
				} `json:"to"`
			} `json:"prompt"`
		} `json:"approval"`
	}
	if json.Unmarshal(ev.Data, &data) != nil || data.Approval.Kind != ApprovalKindDecision ||
		data.Approval.Prompt == nil || data.Approval.Prompt.To == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(data.Approval.Prompt.To.Email))
}

// outsideDeliveryID is deterministic, as member deliveries' ids are, so a
// replayed event enqueues once.
func outsideDeliveryID(eventID, address string) string {
	sum := md5.Sum([]byte(eventID + ":email:" + address))
	return "ntf_" + strings.ToUpper(hex.EncodeToString(sum[:])[:26])
}

// isDecisionEvent reports whether an approval event is about a question,
// which is mailed to its job's starter rather than the whole workspace.
func isDecisionEvent(ev outbox.Event) bool {
	var data struct {
		Approval struct {
			Kind string `json:"kind"`
		} `json:"approval"`
	}
	return json.Unmarshal(ev.Data, &data) == nil && data.Approval.Kind == ApprovalKindDecision
}

// notificationKind maps an event to the email it can trigger, or "" for none.
// A canceled task was stopped by a person, so it does not email; an expired
// one ran out of time without finishing, which its owner needs to hear about
// the same way as a failure.
func notificationKind(ev outbox.Event) string {
	switch ev.Type {
	case outbox.TypeMandateApprovalRequested:
		return NotificationApproval
	case outbox.TypeMandateStatusChanged:
		var data struct {
			Mandate struct {
				Status string `json:"status"`
			} `json:"mandate"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return ""
		}
		switch data.Mandate.Status {
		case "completed":
			return NotificationTaskFinished
		case "failed", "expired":
			return NotificationTaskFailed
		}
	}
	return ""
}
