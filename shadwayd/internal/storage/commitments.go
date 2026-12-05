package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Commitment is one promise as the public API reads it. Status is already the
// contract's five-state projection — the SQL computes it from the runtime's
// finer Phase 8 lifecycle, so no caller ever sees an internal status. The
// internal counterparty link stays out of this read model on purpose.
type Commitment struct {
	ID          string
	OrgID       string
	Mode        string
	MandateID   string
	Direction   string
	Description string
	Status      string
	PartyID     *string
	DueAt       *time.Time
	EvidenceIDs []string
	CreatedBy   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// NewCommitment is one promise to record, in the runtime's own lifecycle
// vocabulary (offered/conditional/active/discharged/...). Resolution matters
// only for discharged; the public projection happens at read time.
type NewCommitment struct {
	ID             string
	OrgID          string
	Mode           string
	MandateID      string
	Direction      string
	Description    string
	Status         string
	Resolution     string
	PartyID        *string
	CounterpartyID *string
	DueAt          *time.Time
	EvidenceIDs    []string
	CreatedBy      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// CreateCommitment records one promise. A nil EvidenceIDs stores as the empty
// array — the column is non-null and "no evidence yet" is not NULL.
func (s *Store) CreateCommitment(ctx context.Context, c NewCommitment) error {
	if c.EvidenceIDs == nil {
		c.EvidenceIDs = []string{}
	}
	err := s.q.InsertCommitment(ctx, sqlcgen.InsertCommitmentParams{
		ID: c.ID, OrgID: c.OrgID, Mode: c.Mode, MandateID: c.MandateID,
		Direction: c.Direction, Description: c.Description, PartyActorID: c.PartyID,
		Status: c.Status, Resolution: c.Resolution, DueAt: c.DueAt,
		EvidenceIds: c.EvidenceIDs, CounterpartyID: c.CounterpartyID,
		CreatedBy: c.CreatedBy, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	})
	if err != nil {
		return fmt.Errorf("storage: insert commitment %s: %w", c.ID, err)
	}
	return nil
}

// GetCommitment reads one commitment within an organization and mode.
func (s *Store) GetCommitment(ctx context.Context, id, orgID, mode string) (Commitment, error) {
	row, err := s.q.GetCommitment(ctx, sqlcgen.GetCommitmentParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Commitment{}, ErrNotFound
	}
	if err != nil {
		return Commitment{}, fmt.Errorf("storage: get commitment %s: %w", id, err)
	}
	return commitmentFromRow(commitmentRow(row)), nil
}

// ListMandateCommitments returns up to limit of one mandate's commitments,
// newest first, narrowed to the given public statuses (empty means all) and
// resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListMandateCommitments(ctx context.Context, orgID, mode, mandateID string, statuses []string, limit int32, afterCreated *time.Time, afterID *string) ([]Commitment, error) {
	if statuses == nil {
		statuses = []string{}
	}
	rows, err := s.q.ListMandateCommitments(ctx, sqlcgen.ListMandateCommitmentsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Statuses: statuses,
		Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list commitments for mandate %s: %w", mandateID, err)
	}
	commitments := make([]Commitment, len(rows))
	for i, row := range rows {
		commitments[i] = commitmentFromRow(commitmentRow(row))
	}
	return commitments, nil
}

// commitmentRow is the shared shape of the get and list rows, which sqlc
// generates as two identical structs. Converting through it keeps one mapper.
type commitmentRow sqlcgen.GetCommitmentRow

func commitmentFromRow(row commitmentRow) Commitment {
	return Commitment{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID,
		Direction: row.Direction, Description: row.Description,
		Status: row.PublicStatus, PartyID: row.PartyActorID, DueAt: row.DueAt,
		EvidenceIDs: row.EvidenceIds, CreatedBy: row.CreatedBy,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}
