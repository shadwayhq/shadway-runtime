package mailboxbind

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// sendStore adapts the app's mailbox_messages persistence to the mailbox
// provider's SendStore port. It resolves the tenant scope from the record's task
// so the provider never sees a tenant id, and on promotion to sent it writes the
// reply bridge correlation that lets an inbound reply wake the sending task.
type sendStore struct {
	store *storage.Store
}

var _ mailbox.SendStore = (*sendStore)(nil)

// GetSend returns the send record for a key, or ErrNotFound for the normal
// pre-send state.
func (a *sendStore) GetSend(ctx context.Context, key string) (mailbox.SendRecord, error) {
	msg, err := a.store.GetMailboxMessage(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return mailbox.SendRecord{}, mailbox.ErrNotFound
	}
	if err != nil {
		return mailbox.SendRecord{}, err
	}
	return toRecord(msg), nil
}

// ClaimSend reserves the send key before dispatch: it resolves the tenant from
// the task and inserts the record once. The returned bool is true only for the
// caller whose insert took the row; a replay or a losing race gets the surviving
// record and dispatches nothing new.
func (a *sendStore) ClaimSend(ctx context.Context, rec mailbox.SendRecord) (mailbox.SendRecord, bool, error) {
	orgID, mode, err := a.scope(ctx, rec.TaskID)
	if err != nil {
		return mailbox.SendRecord{}, false, err
	}
	msg, inserted, err := a.store.ClaimMailboxMessage(ctx, storage.NewMailboxMessage{
		IdempotencyKey: rec.IdempotencyKey, OrgID: orgID, Mode: mode, TaskID: rec.TaskID,
		Ref: rec.Ref, Action: rec.Action, MessageID: rec.MessageID, ThreadID: rec.ThreadID,
		Recipients: rec.To, Subject: rec.Subject, AttemptedAt: rec.AttemptedAt,
	})
	if err != nil {
		return mailbox.SendRecord{}, false, err
	}
	return toRecord(msg), inserted, nil
}

// PutSend applies a send outcome (promotion to sent or rejected). On promotion to
// sent with a known thread, it writes the ('mailbox', 'thread:<id>') correlation,
// tenant-scoped to the send's task — the bridge an inbound reply on that
// conversation resolves through. The correlation is insert-once, so a reply
// within an existing thread (whose correlation the original send already wrote)
// re-asserts the same row harmlessly.
func (a *sendStore) PutSend(ctx context.Context, rec mailbox.SendRecord) error {
	if _, err := a.store.PutMailboxMessage(ctx, rec.IdempotencyKey, storage.MailboxMessagePromotion{
		Status: rec.Status, ErrorCode: rec.ErrorCode, MessageID: rec.MessageID, ThreadID: rec.ThreadID,
	}); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return mailbox.ErrNotFound
		}
		return err
	}
	if rec.Status != storage.MailboxSent || rec.ThreadID == "" {
		return nil
	}
	orgID, mode, err := a.scope(ctx, rec.TaskID)
	if err != nil {
		return err
	}
	if err := a.store.PutCorrelation(ctx, orgID, mode, capabilityMailbox, "thread:"+rec.ThreadID, rec.TaskID); err != nil {
		return fmt.Errorf("mailboxbind: write reply bridge correlation: %w", err)
	}
	return nil
}

// capabilityMailbox is the namespace an inbound reply arrives under — the same
// capability the mailbox translator and ingress correlator use.
const capabilityMailbox = "mailbox"

// toRecord projects a stored row into the provider's SendRecord.
func toRecord(msg storage.MailboxMessage) mailbox.SendRecord {
	return mailbox.SendRecord{
		IdempotencyKey: msg.IdempotencyKey, TaskID: msg.TaskID, Ref: msg.Ref,
		Action: msg.Action, Status: msg.Status, ErrorCode: msg.ErrorCode,
		MessageID: msg.MessageID, ThreadID: msg.ThreadID,
		To: msg.Recipients, Subject: msg.Subject, AttemptedAt: msg.AttemptedAt,
	}
}

// scope resolves the tenant for a task. A send whose task cannot be scoped is a
// wiring fault, not a partial send: it fails before any backend call.
func (a *sendStore) scope(ctx context.Context, taskID string) (string, string, error) {
	tm, err := a.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return "", "", fmt.Errorf("mailboxbind: resolve tenant for task %s: %w", taskID, err)
	}
	return tm.OrgID, tm.Mode, nil
}
