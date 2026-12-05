package service

import (
	"context"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Attention lists and resolves attention items: things in the workspace that
// need a person and that no task owns.
type Attention struct {
	store *storage.Store
	clock shadway.Clock
}

// NewAttention builds the attention use-cases.
func NewAttention(store *storage.Store, clock shadway.Clock) *Attention {
	return &Attention{store: store, clock: clock}
}

// List returns up to limit items after the cursor, newest activity first.
func (a *Attention) List(ctx context.Context, orgID, mode string, f storage.AttentionFilter, limit int32) ([]storage.AttentionItem, error) {
	return a.store.ListAttentionItems(ctx, orgID, mode, f, limit)
}

// Resolve marks an item handled by actorID.
func (a *Attention) Resolve(ctx context.Context, orgID, mode, id, actorID string) (storage.AttentionItem, error) {
	return a.store.ResolveAttentionItem(ctx, id, orgID, mode, actorID, a.clock.Now().UTC())
}
