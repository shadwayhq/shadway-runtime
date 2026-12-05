package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Rule proposal states. A proposal starts proposed; an admin's Add makes it
// added, anyone's Not now dismissed, and someone who can't add rules may
// move it to requested, where it waits for an admin.
const (
	RuleProposed  = "proposed"
	RuleRequested = "requested"
	RuleAdded     = "added"
	RuleDismissed = "dismissed"
)

// ErrProposalSettled is a decision on a proposal that has already moved past
// the state the decision needs.
var ErrProposalSettled = errors.New("storage: rule proposal already decided")

// RuleProposal is a rule Shadway wrote from a conversation and what became of
// it. Rule is the rules.Rule a save creates; Reading is the API view of it as
// it read when proposed.
type RuleProposal struct {
	ID, OrgID, Mode      string
	ThreadID, MessageID  string
	ProposedBy, Sentence string
	Rule, Reading        []byte
	Note                 string
	Status               string
	RuleID, DecidedBy    string
	DecidedAt            *time.Time
	CreatedAt, UpdatedAt time.Time
}

func ruleProposal(r sqlcgen.RuleProposal) RuleProposal {
	return RuleProposal{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, ThreadID: r.ThreadID, MessageID: r.MessageID,
		ProposedBy: r.ProposedBy, Sentence: r.Sentence, Rule: r.Rule, Reading: r.Reading,
		Note: deref(r.Note), Status: r.Status, RuleID: deref(r.RuleID), DecidedBy: deref(r.DecidedBy),
		DecidedAt: r.DecidedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// InsertRuleProposal records a proposal. The id derives from the reply that
// made it, so a retried reply returns the row the first attempt wrote.
func (s *Store) InsertRuleProposal(ctx context.Context, p RuleProposal) (RuleProposal, error) {
	var note *string
	if p.Note != "" {
		note = &p.Note
	}
	row, err := s.q.InsertRuleProposal(ctx, sqlcgen.InsertRuleProposalParams{
		ID: p.ID, OrgID: p.OrgID, Mode: p.Mode, ThreadID: p.ThreadID, MessageID: p.MessageID,
		ProposedBy: p.ProposedBy, Sentence: p.Sentence, Rule: p.Rule, Reading: p.Reading, Note: note,
	})
	if err != nil {
		return RuleProposal{}, fmt.Errorf("storage: insert rule proposal %s: %w", p.ID, err)
	}
	return ruleProposal(row), nil
}

// GetRuleProposal reads one proposal within a tenant and mode.
func (s *Store) GetRuleProposal(ctx context.Context, orgID, mode, id string) (RuleProposal, error) {
	row, err := s.q.GetRuleProposal(ctx, sqlcgen.GetRuleProposalParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return RuleProposal{}, ErrNotFound
	}
	if err != nil {
		return RuleProposal{}, fmt.Errorf("storage: get rule proposal %s: %w", id, err)
	}
	return ruleProposal(row), nil
}

// ThreadRuleProposals lists a conversation's proposals, oldest first. The
// thread is already tenant-checked by the caller that read it.
func (s *Store) ThreadRuleProposals(ctx context.Context, threadID string) ([]RuleProposal, error) {
	rows, err := s.q.ListThreadRuleProposals(ctx, threadID)
	if err != nil {
		return nil, fmt.Errorf("storage: list rule proposals for %s: %w", threadID, err)
	}
	out := make([]RuleProposal, len(rows))
	for i, r := range rows {
		out[i] = ruleProposal(r)
	}
	return out, nil
}

// RequestedRuleProposals lists the proposals waiting on an admin, newest
// first.
func (s *Store) RequestedRuleProposals(ctx context.Context, orgID, mode string, limit int32) ([]RuleProposal, error) {
	rows, err := s.q.ListRequestedRuleProposals(ctx, sqlcgen.ListRequestedRuleProposalsParams{OrgID: orgID, Mode: mode, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list requested rule proposals: %w", err)
	}
	out := make([]RuleProposal, len(rows))
	for i, r := range rows {
		out[i] = ruleProposal(r)
	}
	return out, nil
}

// SettleRuleProposal moves a proposal to status if it is in one of from. A
// proposal in any other state returns ErrProposalSettled.
func (s *Store) SettleRuleProposal(ctx context.Context, orgID, mode, id, status, ruleID, by string, at time.Time, from ...string) (RuleProposal, error) {
	var rule *string
	if ruleID != "" {
		rule = &ruleID
	}
	row, err := s.q.SettleRuleProposal(ctx, sqlcgen.SettleRuleProposalParams{
		Status: status, RuleID: rule, DecidedBy: &by, At: &at, ID: id, OrgID: orgID, Mode: mode, FromStatuses: from,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, getErr := s.GetRuleProposal(ctx, orgID, mode, id); getErr != nil {
			return RuleProposal{}, getErr
		}
		return RuleProposal{}, ErrProposalSettled
	}
	if err != nil {
		return RuleProposal{}, fmt.Errorf("storage: settle rule proposal %s: %w", id, err)
	}
	return ruleProposal(row), nil
}

// AdoptRuleProposal adds a proposal's rule to the workspace in one
// transaction: the proposal becomes added, the rule is saved after the
// others, and the saved rules it covers go. Two admins adding at once, or one
// retrying, leave one rule. An adopted proposal returns as it is; one that
// was dismissed returns ErrProposalSettled.
func (s *Store) AdoptRuleProposal(ctx context.Context, orgID, mode, by, id string, r rules.Rule, covers []string, seed []rules.Rule, at time.Time) (RuleProposal, error) {
	var out RuleProposal
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		// The rule lock comes first so concurrent adds queue behind it
		// before either reads the proposal.
		if err := customizeRules(ctx, q, orgID, mode, by, seed); err != nil {
			return err
		}
		row, err := q.SettleRuleProposal(ctx, sqlcgen.SettleRuleProposalParams{
			Status: RuleAdded, RuleID: &r.ID, DecidedBy: &by, At: &at, ID: id, OrgID: orgID, Mode: mode,
			FromStatuses: []string{RuleProposed, RuleRequested},
		})
		if errors.Is(err, pgx.ErrNoRows) {
			current, getErr := q.GetRuleProposal(ctx, sqlcgen.GetRuleProposalParams{ID: id, OrgID: orgID, Mode: mode})
			switch {
			case errors.Is(getErr, pgx.ErrNoRows):
				return ErrNotFound
			case getErr != nil:
				return fmt.Errorf("storage: get rule proposal %s: %w", id, getErr)
			case current.Status == RuleAdded:
				out = ruleProposal(current)
				return nil
			}
			return ErrProposalSettled
		}
		if err != nil {
			return fmt.Errorf("storage: adopt rule proposal %s: %w", id, err)
		}
		out = ruleProposal(row)
		pos, err := q.NextRulePosition(ctx, sqlcgen.NextRulePositionParams{OrgID: orgID, Mode: mode})
		if err != nil {
			return fmt.Errorf("storage: next rule position: %w", err)
		}
		if _, err := insertRule(ctx, q, orgID, mode, by, pos, r); err != nil {
			return err
		}
		for _, covered := range covers {
			// A covered rule someone already removed is fine.
			if _, err := q.DeleteWorkspaceRule(ctx, sqlcgen.DeleteWorkspaceRuleParams{ID: covered, OrgID: orgID, Mode: mode}); err != nil {
				return fmt.Errorf("storage: delete covered rule %s: %w", covered, err)
			}
		}
		return nil
	})
	return out, err
}
