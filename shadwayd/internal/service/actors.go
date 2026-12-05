package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Actors is the use-cases behind the read-only actor endpoints.
type Actors struct {
	store *storage.Store
}

// NewActors builds the actor use-cases over a store.
func NewActors(store *storage.Store) *Actors { return &Actors{store: store} }

// Actor reads one actor within the caller's organization and mode.
func (s *Actors) Actor(ctx context.Context, orgID, mode, id string) (storage.Actor, error) {
	return s.store.GetActor(ctx, id, orgID, mode)
}

// ActorPage is one page of actors plus whether more follow and the resume cursor.
type ActorPage struct {
	Actors     []storage.Actor
	HasMore    bool
	NextCursor string
}

// ListActors returns a page of actors newest first.
func (s *Actors) ListActors(ctx context.Context, orgID, mode string, limit int, after string) (ActorPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return ActorPage{}, err
	}
	rows, err := s.store.ListActors(ctx, orgID, mode, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return ActorPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(a storage.Actor) (time.Time, string) {
		return a.CreatedAt, a.ID
	})
	return ActorPage{Actors: page, HasMore: hasMore, NextCursor: next}, nil
}
