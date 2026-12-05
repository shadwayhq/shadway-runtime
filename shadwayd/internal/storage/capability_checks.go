package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// First-use check statuses. A revision with no check row has not been checked.
const (
	CheckChecking = "checking"
	CheckPassed   = "passed"
	CheckFailed   = "failed"
)

// RevisionCheck is where a published revision's first-use check stands.
type RevisionCheck struct {
	RevisionID string
	Status     string
	ClaimedBy  string
	LeaseUntil *time.Time
	RetryAfter *time.Time
	Code       string
	Message    string
	CheckedAt  *time.Time
}

// RevisionCheckOutcome is what a finished check found.
type RevisionCheckOutcome struct {
	Passed     bool
	Code       string
	Message    string
	RetryAfter *time.Time
}

func revisionCheckFrom(r sqlcgen.CapabilityRevisionCheck) RevisionCheck {
	return RevisionCheck{
		RevisionID: r.RevisionID, Status: r.Status, ClaimedBy: r.ClaimedBy, LeaseUntil: r.LeaseUntil,
		RetryAfter: r.RetryAfter, Code: r.Code, Message: r.Message, CheckedAt: r.CheckedAt,
	}
}

// RevisionCheck reads a revision's first-use check. ErrNotFound means it has
// not been checked.
func (s *Store) RevisionCheck(ctx context.Context, revisionID string) (RevisionCheck, error) {
	r, err := s.q.GetCapabilityRevisionCheck(ctx, revisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionCheck{}, ErrNotFound
	}
	if err != nil {
		return RevisionCheck{}, fmt.Errorf("storage: get revision check %s: %w", revisionID, err)
	}
	return revisionCheckFrom(r), nil
}

// ClaimRevisionCheck atomically takes a revision's first-use check for the
// caller, until leaseUntil. claimed is false when another holder has a live
// claim, the check already passed, or a failure may not be retried yet; the
// current state is returned either way.
func (s *Store) ClaimRevisionCheck(ctx context.Context, revisionID, orgID, mode, claimedBy string, now, leaseUntil time.Time) (RevisionCheck, bool, error) {
	r, err := s.q.ClaimCapabilityRevisionCheck(ctx, sqlcgen.ClaimCapabilityRevisionCheckParams{
		RevisionID: revisionID, OrgID: orgID, Mode: mode, ClaimedBy: claimedBy, LeaseUntil: &leaseUntil, Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		cur, err := s.RevisionCheck(ctx, revisionID)
		return cur, false, err
	}
	if err != nil {
		return RevisionCheck{}, false, fmt.Errorf("storage: claim revision check %s: %w", revisionID, err)
	}
	return revisionCheckFrom(r), true, nil
}

// FinishRevisionCheck records the outcome of a claim the caller holds. It
// returns ErrNotFound when the claim was taken over, so a slow holder never
// overwrites a newer result.
func (s *Store) FinishRevisionCheck(ctx context.Context, revisionID, claimedBy string, now time.Time, out RevisionCheckOutcome) (RevisionCheck, error) {
	status := CheckFailed
	if out.Passed {
		status = CheckPassed
	}
	r, err := s.q.FinishCapabilityRevisionCheck(ctx, sqlcgen.FinishCapabilityRevisionCheckParams{
		Status: status, RetryAfter: out.RetryAfter, Code: out.Code, Message: out.Message, Now: now,
		RevisionID: revisionID, ClaimedBy: claimedBy,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return RevisionCheck{}, ErrNotFound
	}
	if err != nil {
		return RevisionCheck{}, fmt.Errorf("storage: finish revision check %s: %w", revisionID, err)
	}
	return revisionCheckFrom(r), nil
}
