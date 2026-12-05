package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Facts is the use-cases behind the read-only facts endpoints — a mandate's
// current model of the world. Facts are written by the runtime as it works,
// never through the public API, so this service only reads.
type Facts struct {
	store *storage.Store
}

// NewFacts builds the fact use-cases over a store.
func NewFacts(store *storage.Store) *Facts { return &Facts{store: store} }

// Fact reads one fact within the caller's organization and mode.
func (s *Facts) Fact(ctx context.Context, orgID, mode, id string) (storage.Fact, error) {
	return s.store.GetFact(ctx, id, orgID, mode)
}

// FactPage is one page of facts plus whether more follow and the resume cursor.
type FactPage struct {
	Facts      []storage.Fact
	HasMore    bool
	NextCursor string
}

// ListMandateFacts returns a page of one mandate's current facts, newest first.
// An unknown mandate id yields an empty page, not an error — the listing is
// scoped to the caller's tenant, so absence and non-existence are
// indistinguishable by design.
func (s *Facts) ListMandateFacts(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (FactPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return FactPage{}, err
	}
	rows, err := s.store.ListMandateFacts(ctx, orgID, mode, mandateID,
		int32(limit+1), afterCreated, afterID)
	if err != nil {
		return FactPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(f storage.Fact) (time.Time, string) {
		return f.CreatedAt, f.ID
	})
	return FactPage{Facts: page, HasMore: hasMore, NextCursor: next}, nil
}
