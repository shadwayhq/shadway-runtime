package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Contacts reads contacts and their conversations.
type Contacts struct {
	store *storage.Store
}

// NewContacts builds the contact use-cases.
func NewContacts(store *storage.Store) *Contacts { return &Contacts{store: store} }

// List returns up to limit contacts after the cursor, newest first.
func (c *Contacts) List(ctx context.Context, orgID, mode string, afterAt *time.Time, afterID string, limit int32) ([]storage.Contact, error) {
	return c.store.ListContacts(ctx, orgID, mode, afterAt, afterID, limit)
}

// Get returns one contact with its identities and conversations.
func (c *Contacts) Get(ctx context.Context, orgID, mode, id string) (storage.ContactDetail, error) {
	return c.store.GetContactDetail(ctx, id, orgID, mode)
}

// Messages returns a conversation and up to limit of its messages newest
// first, after the cursor. It fetches one extra row to report hasMore.
func (c *Contacts) Messages(ctx context.Context, orgID, mode, conversationID string, afterAt *time.Time, afterID string, limit int32) (storage.Conversation, []storage.ConversationMessage, bool, error) {
	conv, err := c.store.GetConversation(ctx, conversationID, orgID, mode)
	if err != nil {
		return storage.Conversation{}, nil, false, err
	}
	msgs, err := c.store.ListConversationMessagesPage(ctx, conv.ID, afterAt, afterID, limit+1)
	if err != nil {
		return storage.Conversation{}, nil, false, err
	}
	hasMore := len(msgs) > int(limit)
	if hasMore {
		msgs = msgs[:limit]
	}
	return conv, msgs, hasMore, nil
}

// JobConversations returns the conversations a mandate took part in. An
// unknown mandate is ErrNotFound rather than an empty list.
func (c *Contacts) JobConversations(ctx context.Context, orgID, mode, mandateID string) ([]storage.Conversation, error) {
	if _, err := c.store.GetMandate(ctx, mandateID, orgID, mode); err != nil {
		return nil, err
	}
	return c.store.ListJobConversations(ctx, mandateID, orgID, mode)
}
