package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListContacts implements gen.StrictServerInterface.
func (s *Server) ListContacts(ctx context.Context, req gen.ListContactsRequestObject) (gen.ListContactsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.contacts == nil {
		return gen.ListContacts200JSONResponse{Data: []gen.Contact{}}, nil
	}
	afterAt, afterID, err := decodeAfter(req.Params.After)
	if err != nil {
		return nil, err
	}
	limit := resolveLimit(req.Params.Limit)
	rows, err := s.contacts.List(ctx, p.OrgID, p.Mode, afterAt, afterID, int32(limit+1))
	if err != nil {
		return nil, err
	}
	hasMore := len(rows) > limit
	var next *string
	if hasMore {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		value := cursor.Encode(last.CreatedAt, last.ID)
		next = &value
	}
	data := make([]gen.Contact, 0, len(rows))
	for _, c := range rows {
		data = append(data, contactView(storage.ContactDetail{Contact: c}, false))
	}
	return gen.ListContacts200JSONResponse{Data: data, HasMore: hasMore, NextCursor: next}, nil
}

// GetContact implements gen.StrictServerInterface.
func (s *Server) GetContact(ctx context.Context, req gen.GetContactRequestObject) (gen.GetContactResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.contacts == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such contact.").WithParam("id")
	}
	d, err := s.contacts.Get(ctx, p.OrgID, p.Mode, req.Id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such contact.").WithParam("id")
	}
	if err != nil {
		return nil, err
	}
	return gen.GetContact200JSONResponse(contactView(d, true)), nil
}

// ListConversationMessages implements gen.StrictServerInterface.
func (s *Server) ListConversationMessages(ctx context.Context, req gen.ListConversationMessagesRequestObject) (gen.ListConversationMessagesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.contacts == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such conversation.").WithParam("id")
	}
	afterAt, afterID, err := decodeAfter(req.Params.After)
	if err != nil {
		return nil, err
	}
	conv, msgs, hasMore, err := s.contacts.Messages(ctx, p.OrgID, p.Mode, req.Id, afterAt, afterID, int32(resolveLimit(req.Params.Limit)))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such conversation.").WithParam("id")
	}
	if err != nil {
		return nil, err
	}
	var next *string
	if hasMore {
		last := msgs[len(msgs)-1]
		value := cursor.Encode(last.OccurredAt, last.ID)
		next = &value
	}
	data := make([]gen.ConversationMessage, 0, len(msgs))
	for _, m := range msgs {
		data = append(data, messageView(m))
	}
	return gen.ListConversationMessages200JSONResponse{
		Conversation: conversationView(conv), Data: data, HasMore: hasMore, NextCursor: next,
	}, nil
}

// ListMandateConversations implements gen.StrictServerInterface.
func (s *Server) ListMandateConversations(ctx context.Context, req gen.ListMandateConversationsRequestObject) (gen.ListMandateConversationsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.contacts == nil {
		return gen.ListMandateConversations200JSONResponse{Data: []gen.Conversation{}}, nil
	}
	convs, err := s.contacts.JobConversations(ctx, p.OrgID, p.Mode, string(req.MandateId))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such mandate.").WithParam("mandate_id")
	}
	if err != nil {
		return nil, err
	}
	// A job talks to a handful of contacts, so the list is read whole and
	// paged in memory; the cursor names the last conversation returned.
	if after := derefStr(req.Params.After); after != "" {
		_, id, err := cursor.Decode(after)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		for i, c := range convs {
			if c.ID == id {
				convs = convs[i+1:]
				break
			}
		}
	}
	limit := resolveLimit(req.Params.Limit)
	hasMore := len(convs) > limit
	var next *string
	if hasMore {
		convs = convs[:limit]
		value := cursor.Encode(time.Time{}, convs[len(convs)-1].ID)
		next = &value
	}
	data := make([]gen.Conversation, 0, len(convs))
	for _, c := range convs {
		data = append(data, conversationView(c))
	}
	return gen.ListMandateConversations200JSONResponse{Data: data, HasMore: hasMore, NextCursor: next}, nil
}

// decodeAfter reads an optional (time, id) pagination cursor.
func decodeAfter(after *gen.After) (*time.Time, string, error) {
	raw := derefStr(after)
	if raw == "" {
		return nil, "", nil
	}
	at, id, err := cursor.Decode(raw)
	if err != nil {
		return nil, "", apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
	}
	return &at, id, nil
}

func contactView(d storage.ContactDetail, detail bool) gen.Contact {
	v := gen.Contact{
		Id: d.Contact.ID, Object: gen.ContactObject("contact"),
		DisplayName: d.Contact.DisplayName, CreatedAt: d.Contact.CreatedAt,
	}
	if !detail {
		return v
	}
	identities := make([]gen.ContactIdentity, 0, len(d.Identities))
	for _, i := range d.Identities {
		identities = append(identities, gen.ContactIdentity{
			Kind: gen.ContactIdentityKind(i.Kind), Value: i.Value,
			Status: gen.ContactIdentityStatus(i.Status), VerifiedAt: i.VerifiedAt,
		})
	}
	convs := make([]gen.Conversation, 0, len(d.Conversations))
	for _, c := range d.Conversations {
		convs = append(convs, conversationView(c))
	}
	v.Identities, v.Conversations = &identities, &convs
	return v
}

func conversationView(c storage.Conversation) gen.Conversation {
	return gen.Conversation{
		Id: c.ID, Object: gen.ConversationObject("conversation"), Channel: gen.ConversationChannel(c.Channel),
		ContactId: c.ContactID, ContactAddress: c.ContactAddress, WorkspaceAddress: c.WorkspaceAddress,
		Consent: gen.ConversationConsent(c.Consent), LastMessageAt: c.LastMessageAt,
	}
}

func messageView(m storage.ConversationMessage) gen.ConversationMessage {
	v := gen.ConversationMessage{
		Id: m.ID, Direction: gen.ConversationMessageDirection(m.Direction), Body: m.Body,
		BodyWithheld: m.BodyWithheld, OccurredAt: m.OccurredAt,
	}
	var media []json.RawMessage
	if json.Unmarshal(m.Media, &media) == nil {
		n := len(media)
		v.MediaCount = &n
	}
	if m.MandateID != "" {
		v.MandateId = &m.MandateID
	}
	if m.DeliveryStatus != "" {
		v.DeliveryStatus = &m.DeliveryStatus
	}
	return v
}
