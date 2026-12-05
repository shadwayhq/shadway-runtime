package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Commitments is the use-cases behind the read-only commitment endpoints.
// Commitments are written by the runtime's semantic layer, never through the
// public API, so this service only reads.
type Commitments struct {
	store *storage.Store
}

// NewCommitments builds the commitment use-cases over a store.
func NewCommitments(store *storage.Store) *Commitments { return &Commitments{store: store} }

// Commitment reads one commitment within the caller's organization and mode.
func (s *Commitments) Commitment(ctx context.Context, orgID, mode, id string) (storage.Commitment, error) {
	return s.store.GetCommitment(ctx, id, orgID, mode)
}

// CommitmentPage is one page of commitments plus whether more follow and the
// resume cursor.
type CommitmentPage struct {
	Commitments []storage.Commitment
	HasMore     bool
	NextCursor  string
}

// ListMandateCommitments returns a page of one mandate's commitments, newest
// first, narrowed to the given public statuses (empty means all). An unknown
// mandate id yields an empty page, not an error — the listing is scoped to the
// caller's tenant, so absence and non-existence are indistinguishable by design.
func (s *Commitments) ListMandateCommitments(ctx context.Context, orgID, mode, mandateID string, statuses []string, limit int, after string) (CommitmentPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return CommitmentPage{}, err
	}
	rows, err := s.store.ListMandateCommitments(ctx, orgID, mode, mandateID,
		statuses, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return CommitmentPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(c storage.Commitment) (time.Time, string) {
		return c.CreatedAt, c.ID
	})
	return CommitmentPage{Commitments: page, HasMore: hasMore, NextCursor: next}, nil
}
