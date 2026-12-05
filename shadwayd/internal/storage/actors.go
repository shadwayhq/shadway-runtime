package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Actor is a participant referenced by mandates, events, and decisions — a
// machine actor minted per API key, or (later) a human from a dashboard
// identity. Actors are read-only over the API: the audit trail owns them.
type Actor struct {
	ID          string
	OrgID       string
	Mode        string
	Type        string
	DisplayName string
	APIKeyID    *string
	Metadata    []byte
	CreatedAt   time.Time
}

// GetActor reads one actor within an organization and mode.
func (s *Store) GetActor(ctx context.Context, id, orgID, mode string) (Actor, error) {
	row, err := s.q.GetActor(ctx, sqlcgen.GetActorParams{ID: id, OrgID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Actor{}, ErrNotFound
	}
	if err != nil {
		return Actor{}, fmt.Errorf("storage: get actor %s: %w", id, err)
	}
	// GetActor keys on (id, org); enforce the mode scope here so an actor is
	// invisible across the live/test boundary like every other resource.
	if row.Mode != mode {
		return Actor{}, ErrNotFound
	}
	return actorFromRow(row), nil
}

// ListActors returns up to limit actors for an org and mode, newest first,
// resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListActors(ctx context.Context, orgID, mode string, limit int32, afterCreated *time.Time, afterID *string) ([]Actor, error) {
	rows, err := s.q.ListActors(ctx, sqlcgen.ListActorsParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list actors for %s/%s: %w", orgID, mode, err)
	}
	actors := make([]Actor, len(rows))
	for i, row := range rows {
		actors[i] = actorFromRow(row)
	}
	return actors, nil
}

func actorFromRow(row sqlcgen.Actor) Actor {
	return Actor{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Type: row.Type,
		DisplayName: row.DisplayName, APIKeyID: row.ApiKeyID, Metadata: row.Metadata,
		CreatedAt: row.CreatedAt,
	}
}
