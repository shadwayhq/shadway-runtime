package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ListAttentionItems implements gen.StrictServerInterface.
func (s *Server) ListAttentionItems(ctx context.Context, req gen.ListAttentionItemsRequestObject) (gen.ListAttentionItemsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.attention == nil {
		return gen.ListAttentionItems200JSONResponse{Data: []gen.AttentionItem{}}, nil
	}
	var f storage.AttentionFilter
	if req.Params.Status != nil {
		f.Status = string(*req.Params.Status)
	}
	if after := derefStr(req.Params.After); after != "" {
		at, id, err := cursor.Decode(after)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		f.AfterAt, f.AfterID = &at, id
	}
	limit := resolveLimit(req.Params.Limit)
	items, err := s.attention.List(ctx, p.OrgID, p.Mode, f, int32(limit+1))
	if err != nil {
		return nil, err
	}
	hasMore := len(items) > limit
	var next *string
	if hasMore {
		items = items[:limit]
		last := items[len(items)-1]
		value := cursor.Encode(last.UpdatedAt, last.ID)
		next = &value
	}
	data := make([]gen.AttentionItem, 0, len(items))
	for _, item := range items {
		data = append(data, attentionView(item))
	}
	return gen.ListAttentionItems200JSONResponse{Data: data, HasMore: hasMore, NextCursor: next}, nil
}

// ResolveAttentionItem implements gen.StrictServerInterface.
func (s *Server) ResolveAttentionItem(ctx context.Context, req gen.ResolveAttentionItemRequestObject) (gen.ResolveAttentionItemResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if s.attention == nil {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such attention item.")
	}
	item, err := s.attention.Resolve(ctx, p.OrgID, p.Mode, req.Id, p.ActorID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, apierror.New(apierror.CodeResourceMissing, "No such attention item.").WithParam("id")
	}
	if err != nil {
		return nil, err
	}
	return gen.ResolveAttentionItem200JSONResponse(attentionView(item)), nil
}

func attentionView(item storage.AttentionItem) gen.AttentionItem {
	v := gen.AttentionItem{
		Id: item.ID, Object: gen.AttentionItemObject("attention_item"), Kind: gen.AttentionItemKind(item.Kind),
		Status: gen.AttentionItemStatus(item.Status), Summary: item.Summary, MessageCount: item.MessageCount,
		ResolvedAt: item.ResolvedAt, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
	}
	v.Conversation.Id = item.ConversationID
	v.Conversation.ContactId = item.ContactID
	v.Conversation.ContactAddress = item.ContactAddress
	v.Conversation.WorkspaceAddress = item.WorkspaceAddress
	return v
}
