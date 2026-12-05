package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Fact is one belief a mandate holds about the world, by key, as stored. Value
// is the raw JSON of the believed value. ValidUntil, when set, is the point past
// which the belief is considered stale. Facts are written by the runtime, never
// through the public API, so only reads live here.
type Fact struct {
	ID         string
	OrgID      string
	Mode       string
	MandateID  string
	Key        string
	Value      []byte
	Status     string
	SourceKind string
	SourceRef  string
	ObservedAt time.Time
	ValidUntil *time.Time
	CreatedAt  time.Time
}

// GetFact reads one fact within an organization and mode.
func (s *Store) GetFact(ctx context.Context, id, orgID, mode string) (Fact, error) {
	row, err := s.q.GetFact(ctx, sqlcgen.GetFactParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Fact{}, ErrNotFound
	}
	if err != nil {
		return Fact{}, fmt.Errorf("storage: get fact %s: %w", id, err)
	}
	return factFromRow(row), nil
}

// ListMandateFacts returns up to limit of one mandate's current facts (nothing
// has superseded them), newest first, resuming strictly after the (afterCreated,
// afterID) cursor when set.
func (s *Store) ListMandateFacts(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]Fact, error) {
	rows, err := s.q.ListMandateFacts(ctx, sqlcgen.ListMandateFactsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID,
		Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list facts for mandate %s: %w", mandateID, err)
	}
	facts := make([]Fact, len(rows))
	for i, row := range rows {
		facts[i] = factFromRow(row)
	}
	return facts, nil
}

func factFromRow(row sqlcgen.Fact) Fact {
	return Fact{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID,
		Key: row.Key, Value: row.Value, Status: row.Status,
		SourceKind: row.SourceKind, SourceRef: row.SourceRef,
		ObservedAt: row.ObservedAt, ValidUntil: row.ValidUntil, CreatedAt: row.CreatedAt,
	}
}
