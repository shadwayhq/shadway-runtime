package smsbind

import (
	"context"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// SendOwnershipOTP is called only after the acquisition delivery intent commits.
// The dedicated platform number is explicit; no customer's sender is selected.
func (b *Binding) SendOwnershipOTP(ctx context.Context, from, destination, code, id string) error {
	_, err := b.client.Send(ctx, shadway.Credentials{Ref: from}, sms.SendRequest{To: destination, Body: "Your Shadway verification code is " + code + ". It expires in 10 minutes. Do not share this code.", IdempotencyKey: id})
	return err
}

// Acknowledge sends the one neutral acknowledgment a contact gets when no
// agent answers their text. It sends from the number they texted, only to a
// recipient the workspace's plan permits and who has not opted out, and
// records the text in the conversation. Telnyx has no idempotency key, so
// the caller guarantees at most one call per attention item.
func (b *Binding) Acknowledge(ctx context.Context, conv storage.Conversation, text string) error {
	if conv.Consent == storage.ConsentOptedOut {
		return nil
	}
	allowed, err := b.sender.guard.Phone(ctx, conv.OrgID, conv.ContactAddress)
	if err != nil || !allowed {
		return err
	}
	msg, err := b.client.Send(ctx, shadway.Credentials{Ref: conv.WorkspaceAddress},
		sms.SendRequest{To: conv.ContactAddress, Body: text})
	if errors.Is(err, sms.ErrRecipientOptedOut) {
		return b.sender.conversations.SetConversationConsent(ctx, conv.ID, storage.ConsentOptedOut, time.Now().UTC())
	}
	if err != nil {
		return err
	}
	return b.sender.conversations.RecordOutboundMessage(ctx, storage.OutboundMessage{
		Conversation: conv, ProviderMessageID: msg.ID, Body: text, Parts: msg.Parts,
		Status: msg.Status, OccurredAt: time.Now().UTC(),
	})
}
