package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ContactDetail is a contact with its addresses and threads, the contact
// page's whole view.
type ContactDetail struct {
	Contact       Contact
	Identities    []ContactIdentity
	Conversations []Conversation
}

// ListContacts returns up to limit contacts after the (createdAt, id) cursor,
// newest first.
func (s *Store) ListContacts(ctx context.Context, orgID, mode string, afterAt *time.Time, afterID string, limit int32) ([]Contact, error) {
	rows, err := s.q.ListContacts(ctx, sqlcgen.ListContactsParams{
		OrgID: orgID, Mode: mode, CursorAt: afterAt, CursorID: strPtr(afterID), Lim: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list contacts: %w", err)
	}
	out := make([]Contact, 0, len(rows))
	for _, r := range rows {
		out = append(out, toContact(r))
	}
	return out, nil
}

// GetContactDetail reads one contact with its identities and conversations.
func (s *Store) GetContactDetail(ctx context.Context, id, orgID, mode string) (ContactDetail, error) {
	row, err := s.q.GetContact(ctx, sqlcgen.GetContactParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return ContactDetail{}, ErrNotFound
	}
	if err != nil {
		return ContactDetail{}, fmt.Errorf("storage: get contact %s: %w", id, err)
	}
	identities, err := s.q.ListContactIdentities(ctx, id)
	if err != nil {
		return ContactDetail{}, fmt.Errorf("storage: list contact identities: %w", err)
	}
	convs, err := s.q.ListContactConversations(ctx, sqlcgen.ListContactConversationsParams{ContactID: id, OrgID: orgID, Mode: mode})
	if err != nil {
		return ContactDetail{}, fmt.Errorf("storage: list contact conversations: %w", err)
	}
	d := ContactDetail{Contact: toContact(row)}
	for _, r := range identities {
		d.Identities = append(d.Identities, toContactIdentity(r))
	}
	for _, r := range convs {
		d.Conversations = append(d.Conversations, toConversation(r))
	}
	return d, nil
}

// ListJobConversations returns the conversations a job took part in, most
// recently active first.
func (s *Store) ListJobConversations(ctx context.Context, mandateID, orgID, mode string) ([]Conversation, error) {
	rows, err := s.q.ListJobConversations(ctx, sqlcgen.ListJobConversationsParams{MandateID: mandateID, OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list job conversations: %w", err)
	}
	out := make([]Conversation, 0, len(rows))
	for _, r := range rows {
		out = append(out, toConversation(r))
	}
	return out, nil
}

// ListConversationMessagesPage returns up to limit messages newest first,
// after the (afterAt, afterID) cursor when set.
func (s *Store) ListConversationMessagesPage(ctx context.Context, conversationID string, afterAt *time.Time, afterID string, limit int32) ([]ConversationMessage, error) {
	rows, err := s.q.ListConversationMessages(ctx, sqlcgen.ListConversationMessagesParams{
		ConversationID: conversationID, CursorAt: afterAt, CursorID: strPtr(afterID), Lim: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list conversation messages: %w", err)
	}
	out := make([]ConversationMessage, 0, len(rows))
	for _, r := range rows {
		out = append(out, toConversationMessage(r))
	}
	return out, nil
}

func toContact(r sqlcgen.Contact) Contact {
	return Contact{ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, DisplayName: r.DisplayName, CreatedAt: r.CreatedAt}
}
