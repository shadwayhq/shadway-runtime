package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Digest statuses, matching approval_digests.status.
const (
	DigestClaimed = "claimed"
	DigestSent    = "sent"
	DigestSkipped = "skipped"
	DigestFailed  = "failed"
)

// DigestSubscriber is a person due today's approval digest.
type DigestSubscriber struct {
	OrgID   string
	OrgName string
	UserID  string
}

// DigestApproval is one live approval waiting on a digest's reader.
type DigestApproval struct {
	ID          string
	MandateID   string
	Objective   string
	Question    string
	Capability  string
	Audience    []string
	RequestedAt time.Time
	ExpiresAt   time.Time
}

// DigestSubscribers lists up to limit people due day's digest.
func (s *Store) DigestSubscribers(ctx context.Context, day, now time.Time, limit int32) ([]DigestSubscriber, error) {
	rows, err := s.q.DigestSubscribers(ctx, sqlcgen.DigestSubscribersParams{DigestDate: day, Now: now, MaxRows: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list digest subscribers: %w", err)
	}
	out := make([]DigestSubscriber, len(rows))
	for i, row := range rows {
		out[i] = DigestSubscriber{OrgID: row.OrgID, OrgName: row.OrgName, UserID: row.UserID}
	}
	return out, nil
}

// ClaimApprovalDigest takes one person's digest for day until leaseUntil. It
// returns false when another worker holds it or it is already settled, and
// the attempt number otherwise.
func (s *Store) ClaimApprovalDigest(ctx context.Context, orgID, userID string, day, now, leaseUntil time.Time) (bool, int, error) {
	attempts, err := s.q.ClaimApprovalDigest(ctx, sqlcgen.ClaimApprovalDigestParams{
		OrgID: orgID, UserID: userID, DigestDate: day, LeaseUntil: leaseUntil, Now: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("storage: claim approval digest: %w", err)
	}
	return true, int(attempts), nil
}

// SettleApprovalDigest records how one person's digest for day ended.
func (s *Store) SettleApprovalDigest(ctx context.Context, orgID, userID string, day time.Time, status string, approvals int, detail string) error {
	if err := s.q.SettleApprovalDigest(ctx, sqlcgen.SettleApprovalDigestParams{
		Status: status, Approvals: int32(approvals), Detail: strPtr(detail), OrgID: orgID, UserID: userID, DigestDate: day,
	}); err != nil {
		return fmt.Errorf("storage: settle approval digest: %w", err)
	}
	return nil
}

// PendingApprovalsFor lists the live approvals waiting on one person, oldest
// first: routed to them or a role they fill, routed to them as an escalated
// backup, or unrouted.
func (s *Store) PendingApprovalsFor(ctx context.Context, orgID, userID string) ([]DigestApproval, error) {
	rows, err := s.q.PendingApprovalsFor(ctx, sqlcgen.PendingApprovalsForParams{OrgID: orgID, UserID: userID})
	if err != nil {
		return nil, fmt.Errorf("storage: list approvals for digest: %w", err)
	}
	out := make([]DigestApproval, len(rows))
	for i, row := range rows {
		var action struct {
			Capability string `json:"capability"`
		}
		_ = json.Unmarshal(row.Action, &action)
		out[i] = DigestApproval{
			ID: row.ID, MandateID: row.MandateID, Objective: row.Objective, Question: row.Question,
			Capability: action.Capability, Audience: row.Audience, RequestedAt: row.RequestedAt, ExpiresAt: row.ExpiresAt,
		}
	}
	return out, nil
}
