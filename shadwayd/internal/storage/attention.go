package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Attention item kinds and states.
const (
	AttentionInboundMessage = "inbound_message"
	AttentionOpen           = "open"
	AttentionResolved       = "resolved"
)

// AttentionItem is something that needs a person and that no job owns.
type AttentionItem struct {
	ID, OrgID, Mode, Kind, Status    string
	ConversationID, MessageID        string
	ContactID                        string
	ContactAddress, WorkspaceAddress string
	Summary                          string
	MessageCount                     int
	ResolvedBy                       string
	ResolvedAt                       *time.Time
	CreatedAt, UpdatedAt             time.Time
}

// AttentionRaise opens (or adds to) the item for a conversation.
type AttentionRaise struct {
	Conversation Conversation
	MessageID    string
	Summary      string
}

// RaiseAttention opens an item for a conversation's unhandled message, or
// folds the message into the item already open for it. Only a new item
// queues email, in the same transaction, so a burst of texts pages people
// once. Test-mode items never email, as test-mode tasks never do.
func (s *Store) RaiseAttention(ctx context.Context, r AttentionRaise) (AttentionItem, bool, error) {
	var item AttentionItem
	var created bool
	c := r.Conversation
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.RaiseAttentionItem(ctx, sqlcgen.RaiseAttentionItemParams{
			ID: ids.New("att"), OrgID: c.OrgID, Mode: c.Mode, Kind: AttentionInboundMessage,
			ConversationID: c.ID, MessageID: r.MessageID, Summary: r.Summary,
		})
		if err != nil {
			return fmt.Errorf("storage: raise attention item: %w", err)
		}
		item = AttentionItem{
			ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Kind: row.Kind, Status: row.Status,
			ConversationID: row.ConversationID, MessageID: row.MessageID, ContactID: c.ContactID,
			ContactAddress: c.ContactAddress, WorkspaceAddress: c.WorkspaceAddress,
			Summary: row.Summary, MessageCount: int(row.MessageCount),
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		}
		created = row.Inserted
		if !created || c.Mode != "live" {
			return nil
		}
		if err := q.EnqueueAttentionDeliveries(ctx, sqlcgen.EnqueueAttentionDeliveriesParams{
			AttentionItemID: row.ID, Kind: NotificationInboundMessage, OrgID: c.OrgID,
		}); err != nil {
			return fmt.Errorf("storage: enqueue attention email: %w", err)
		}
		return nil
	})
	return item, created, err
}

// AttentionFilter narrows a list. An empty Status lists every state.
type AttentionFilter struct {
	Status string
	// After resumes strictly after the (UpdatedAt, ID) of a previous page.
	AfterAt *time.Time
	AfterID string
}

// ListAttentionItems returns up to limit items, newest activity first.
func (s *Store) ListAttentionItems(ctx context.Context, orgID, mode string, f AttentionFilter, limit int32) ([]AttentionItem, error) {
	rows, err := s.q.ListAttentionItems(ctx, sqlcgen.ListAttentionItemsParams{
		OrgID: orgID, Mode: mode, Status: strPtr(f.Status), CursorAt: f.AfterAt, CursorID: strPtr(f.AfterID), Lim: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list attention items: %w", err)
	}
	out := make([]AttentionItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, AttentionItem{
			ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, Kind: r.Kind, Status: r.Status,
			ConversationID: r.ConversationID, MessageID: r.MessageID, ContactID: r.ContactID,
			ContactAddress: r.ContactAddress, WorkspaceAddress: r.WorkspaceAddress,
			Summary: r.Summary, MessageCount: int(r.MessageCount), ResolvedBy: derefStr(r.ResolvedBy),
			ResolvedAt: r.ResolvedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

// GetAttentionItem reads one item in a tenant scope.
func (s *Store) GetAttentionItem(ctx context.Context, id, orgID, mode string) (AttentionItem, error) {
	r, err := s.q.GetAttentionItem(ctx, sqlcgen.GetAttentionItemParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return AttentionItem{}, ErrNotFound
	}
	if err != nil {
		return AttentionItem{}, fmt.Errorf("storage: get attention item: %w", err)
	}
	return AttentionItem{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, Kind: r.Kind, Status: r.Status,
		ConversationID: r.ConversationID, MessageID: r.MessageID, ContactID: r.ContactID,
		ContactAddress: r.ContactAddress, WorkspaceAddress: r.WorkspaceAddress,
		Summary: r.Summary, MessageCount: int(r.MessageCount), ResolvedBy: derefStr(r.ResolvedBy),
		ResolvedAt: r.ResolvedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}, nil
}

// ResolveAttentionItem closes an open item. Resolving one that is already
// resolved returns it unchanged, so a retried request succeeds.
func (s *Store) ResolveAttentionItem(ctx context.Context, id, orgID, mode, resolvedBy string, at time.Time) (AttentionItem, error) {
	_, err := s.q.ResolveAttentionItem(ctx, sqlcgen.ResolveAttentionItemParams{
		ResolvedBy: resolvedBy, At: at, ID: id, OrgID: orgID, Mode: mode,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return AttentionItem{}, fmt.Errorf("storage: resolve attention item: %w", err)
	}
	return s.GetAttentionItem(ctx, id, orgID, mode)
}
