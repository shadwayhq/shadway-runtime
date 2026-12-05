package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Answer-link channels.
const (
	LinkChannelEmail = "email"
	LinkChannelSMS   = "sms"
)

// DecisionLink is a token issued to one person to answer one decision from
// one channel without signing in. A workspace member's link carries their
// sign-in id and actor; an outside person's carries only their address. Only
// hashes of the token and the reply key are kept.
type DecisionLink struct {
	TokenHash      []byte
	ReplyHash      []byte
	ApprovalID     string
	OrgID          string
	OrgName        string
	Mode           string
	RecipientUser  string
	RecipientActor string
	RecipientEmail string
	Channel        string
	OpenedAt       *time.Time
	AnsweredAt     *time.Time
}

// Outside reports whether the link is for someone outside the workspace.
func (l DecisionLink) Outside() bool { return l.RecipientUser == "" }

// EnsureDecisionLink records a link. Recording the same token again is a
// no-op apart from filling a reply key or address an older row lacks, which
// is what makes a retried email safe.
func (s *Store) EnsureDecisionLink(ctx context.Context, l DecisionLink) error {
	if len(l.TokenHash) != 32 {
		return errors.New("storage: a decision link needs a 32-byte token hash")
	}
	if l.RecipientUser == "" && l.RecipientEmail == "" {
		return errors.New("storage: a decision link needs a member or an address")
	}
	if err := s.q.EnsureDecisionLink(ctx, sqlcgen.EnsureDecisionLinkParams{
		TokenHash: l.TokenHash, ApprovalID: l.ApprovalID, OrgID: l.OrgID, Mode: l.Mode, Channel: l.Channel,
		RecipientUser: strPtr(l.RecipientUser), RecipientActor: strPtr(l.RecipientActor),
		RecipientEmail: strPtr(l.RecipientEmail), ReplyHash: l.ReplyHash,
	}); err != nil {
		return fmt.Errorf("storage: record decision link for %s: %w", l.ApprovalID, err)
	}
	return nil
}

// GetDecisionLink resolves a token hash. ErrNotFound for any token the
// runtime never issued.
func (s *Store) GetDecisionLink(ctx context.Context, tokenHash []byte) (DecisionLink, error) {
	row, err := s.q.GetDecisionLink(ctx, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return DecisionLink{}, ErrNotFound
	}
	if err != nil {
		return DecisionLink{}, fmt.Errorf("storage: get decision link: %w", err)
	}
	return DecisionLink{
		TokenHash: row.TokenHash, ApprovalID: row.ApprovalID, OrgID: row.OrgID, OrgName: row.OrgName,
		Mode: row.Mode, RecipientUser: derefStr(row.RecipientUser), RecipientActor: derefStr(row.RecipientActor),
		RecipientEmail: derefStr(row.RecipientEmail), Channel: row.Channel, OpenedAt: row.OpenedAt, AnsweredAt: row.AnsweredAt,
	}, nil
}

// GetDecisionLinkByReply resolves a reply key's hash to its link.
func (s *Store) GetDecisionLinkByReply(ctx context.Context, replyHash []byte) (DecisionLink, error) {
	row, err := s.q.GetDecisionLinkByReply(ctx, replyHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return DecisionLink{}, ErrNotFound
	}
	if err != nil {
		return DecisionLink{}, fmt.Errorf("storage: get decision link by reply: %w", err)
	}
	return DecisionLink{
		TokenHash: row.TokenHash, ReplyHash: replyHash, ApprovalID: row.ApprovalID, OrgID: row.OrgID, OrgName: row.OrgName,
		Mode: row.Mode, RecipientUser: derefStr(row.RecipientUser), RecipientActor: derefStr(row.RecipientActor),
		RecipientEmail: derefStr(row.RecipientEmail), Channel: row.Channel, OpenedAt: row.OpenedAt, AnsweredAt: row.AnsweredAt,
	}, nil
}

// MarkDecisionLinkOpened stamps the first time the link's page was opened.
func (s *Store) MarkDecisionLinkOpened(ctx context.Context, tokenHash []byte, at time.Time) error {
	if err := s.q.MarkDecisionLinkOpened(ctx, sqlcgen.MarkDecisionLinkOpenedParams{TokenHash: tokenHash, OpenedAt: &at}); err != nil {
		return fmt.Errorf("storage: mark decision link opened: %w", err)
	}
	return nil
}

// MarkDecisionLinkAnswered stamps the link that answered its decision.
func (s *Store) MarkDecisionLinkAnswered(ctx context.Context, tokenHash []byte, at time.Time) error {
	if err := s.q.MarkDecisionLinkAnswered(ctx, sqlcgen.MarkDecisionLinkAnsweredParams{TokenHash: tokenHash, AnsweredAt: &at}); err != nil {
		return fmt.Errorf("storage: mark decision link answered: %w", err)
	}
	return nil
}

// ActorForUser maps a person's sign-in id to their actor in a workspace.
// ErrNotFound when they have never signed in to it.
func (s *Store) ActorForUser(ctx context.Context, userID, orgID string) (string, error) {
	actor, err := s.q.ActorForUser(ctx, sqlcgen.ActorForUserParams{ExternalUserID: userID, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: actor for %s: %w", userID, err)
	}
	return actor, nil
}

// MandateStarterUser is the sign-in id of the person who started a job, or
// "" when it was started by an API key.
func (s *Store) MandateStarterUser(ctx context.Context, mandateID string) (string, error) {
	user, err := s.q.MandateStarterUser(ctx, mandateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("storage: starter of %s: %w", mandateID, err)
	}
	return user, nil
}
