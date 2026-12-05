package emailbind

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/providers/email"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxBodyBytes caps an authored email body before it is sealed. Model-authored
// data amplifies into state and the ledger, so the ceiling is deliberately tight
// (the ~1 MB provider limit is a transport bound, not a storage budget).
const maxBodyBytes = 64 << 10

// sendStore adapts the app's email_messages persistence to the email provider's
// SendStore port. It seals the authored body at rest and resolves the tenant
// scope from the record's task, so the provider never sees a tenant id or a
// cipher — only the send record it authored.
type sendStore struct {
	store  *storage.Store
	cipher *secrets.Cipher
}

var _ email.SendStore = (*sendStore)(nil)

// GetSend returns the send record for a key, with its body decrypted.
func (a *sendStore) GetSend(ctx context.Context, key string) (email.SendRecord, error) {
	msg, err := a.store.GetEmailMessage(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return email.SendRecord{}, email.ErrNotFound
	}
	if err != nil {
		return email.SendRecord{}, err
	}
	return a.toRecord(msg)
}

// ClaimSend reserves the send key before dispatch: it seals the body, resolves
// the tenant from the task, and inserts the record once. The returned bool is
// true only for the caller whose insert took the row; a replay or a losing race
// gets the surviving record and dispatches nothing new.
func (a *sendStore) ClaimSend(ctx context.Context, rec email.SendRecord) (email.SendRecord, bool, error) {
	if len(rec.Body) > maxBodyBytes {
		return email.SendRecord{}, false, fmt.Errorf("emailbind: authored body %d bytes exceeds %d cap", len(rec.Body), maxBodyBytes)
	}
	orgID, mode, err := a.scope(ctx, rec.TaskID)
	if err != nil {
		return email.SendRecord{}, false, err
	}
	sealed, err := a.cipher.SealFor(secrets.EmailMessageBodyPurpose(orgID, mode, rec.IdempotencyKey), []byte(rec.Body))
	if err != nil {
		return email.SendRecord{}, false, fmt.Errorf("emailbind: seal email body: %w", err)
	}
	msg, inserted, err := a.store.ClaimEmailMessage(ctx, storage.NewEmailMessage{
		IdempotencyKey: rec.IdempotencyKey, OrgID: orgID, Mode: mode, TaskID: rec.TaskID,
		Ref: rec.Ref, Action: "email.send", FromAddress: rec.From,
		Recipients: rec.To, CC: rec.CC, BCC: rec.BCC, ReplyTo: rec.ReplyTo,
		Subject: rec.Subject, RequestHash: rec.RequestHash,
		BodyCiphertext: sealed, BodyHTML: rec.HTML, AttemptedAt: rec.AttemptedAt,
	})
	if err != nil {
		return email.SendRecord{}, false, err
	}
	// The winner already holds the plaintext it passed in; reconstructing from the
	// stored row is what makes a losing race return the original request.
	out, err := a.toRecord(msg)
	if err != nil {
		return email.SendRecord{}, false, err
	}
	return out, inserted, nil
}

// mailboxCapability is the namespace a reply to a sent email arrives under. The
// email send writes its RFC Message-ID as a mailbox correlation so an inbound
// reply — a mailbox event — resolves back to the sending task: the cross-provider
// bridge. The key is written only once the RFC id is known (post-enrichment),
// never from a missing id, and is insert-once so a replay never disturbs it.
// emailCapability is the same bridge for a reply Resend receives at the
// Shadway address itself.
const (
	mailboxCapability = "mailbox"
	emailCapability   = "email"
)

// PutSend applies a send outcome (promotion to sent/rejected, or RFC-id
// enrichment). The canonical request and sealed body are never rewritten. When
// the outcome carries a newly-known RFC Message-ID, it also writes the reply
// bridge correlation, tenant-scoped to the send's task.
func (a *sendStore) PutSend(ctx context.Context, rec email.SendRecord) error {
	_, err := a.store.PutEmailMessage(ctx, rec.IdempotencyKey, storage.EmailMessagePromotion{
		Status: rec.Status, ErrorCode: rec.ErrorCode,
		ProviderMessageID: rec.MessageID, RFCMessageID: rec.RFCMessageID,
	})
	if errors.Is(err, storage.ErrNotFound) {
		return email.ErrNotFound
	}
	if err != nil {
		return err
	}
	if rec.RFCMessageID == "" {
		return nil
	}
	orgID, mode, err := a.scope(ctx, rec.TaskID)
	if err != nil {
		return err
	}
	// rec.RFCMessageID is already canonical (the provider stores it that way), so
	// it matches the key a mailbox reply's In-Reply-To reduces to.
	if err := a.store.PutCorrelation(ctx, orgID, mode, mailboxCapability, "rfc822:"+rec.RFCMessageID, rec.TaskID); err != nil {
		return fmt.Errorf("emailbind: write reply bridge correlation: %w", err)
	}
	// And under email, for a reply that comes back to the Shadway address
	// itself, which Resend receives.
	if err := a.store.PutCorrelation(ctx, orgID, mode, emailCapability, "rfc822:"+rec.RFCMessageID, rec.TaskID); err != nil {
		return fmt.Errorf("emailbind: write reply correlation: %w", err)
	}
	return nil
}

// GetSendByMessageID resolves a Resend id to its send record — the ownership
// check behind email.get_delivery reads it before any provider call.
func (a *sendStore) GetSendByMessageID(ctx context.Context, messageID string) (email.SendRecord, error) {
	msg, err := a.store.GetEmailMessageByProviderID(ctx, messageID)
	if errors.Is(err, storage.ErrNotFound) {
		return email.SendRecord{}, email.ErrNotFound
	}
	if err != nil {
		return email.SendRecord{}, err
	}
	return a.toRecord(msg)
}

// toRecord decrypts the stored body and projects the row into a SendRecord.
func (a *sendStore) toRecord(msg storage.EmailMessage) (email.SendRecord, error) {
	body, err := a.cipher.OpenFor(secrets.EmailMessageBodyPurpose(msg.OrgID, msg.Mode, msg.IdempotencyKey), msg.BodyCiphertext)
	if err != nil {
		return email.SendRecord{}, fmt.Errorf("emailbind: open email body for %s: %w", msg.IdempotencyKey, err)
	}
	return email.SendRecord{
		IdempotencyKey: msg.IdempotencyKey, TaskID: msg.TaskID, Ref: msg.Ref,
		Status: msg.Status, ErrorCode: msg.ErrorCode,
		From: msg.FromAddress, To: msg.Recipients, CC: msg.CC, BCC: msg.BCC,
		ReplyTo: msg.ReplyTo, Subject: msg.Subject, Body: string(body), HTML: msg.BodyHTML,
		RequestHash: msg.RequestHash, MessageID: msg.ProviderMessageID,
		RFCMessageID: msg.RFCMessageID, AttemptedAt: msg.AttemptedAt,
	}, nil
}

// scope resolves the tenant for a task. A send whose task cannot be scoped is a
// wiring fault, not a partial send: it fails before any provider call.
func (a *sendStore) scope(ctx context.Context, taskID string) (string, string, error) {
	tm, err := a.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return "", "", fmt.Errorf("emailbind: resolve tenant for task %s: %w", taskID, err)
	}
	return tm.OrgID, tm.Mode, nil
}
