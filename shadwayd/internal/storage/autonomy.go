package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// MandateEvent is the part of an event feedback needs.
type MandateEvent struct {
	ID        string
	MandateID string
	Type      string
	Data      json.RawMessage
}

// GetMandateEvent reads one event within a tenant and mode.
func (s *Store) GetMandateEvent(ctx context.Context, id, orgID, mode string) (MandateEvent, error) {
	row, err := s.q.GetMandateEvent(ctx, sqlcgen.GetMandateEventParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return MandateEvent{}, ErrNotFound
	}
	if err != nil {
		return MandateEvent{}, fmt.Errorf("storage: get event %s: %w", id, err)
	}
	return MandateEvent{ID: row.ID, MandateID: row.MandateID, Type: row.Type, Data: row.Data}, nil
}

// NewAutonomyFeedback is a person's "this should have asked me" on one
// executed action, the tightening rule offered in reply, and its eval case.
type NewAutonomyFeedback struct {
	OrgID     string
	Mode      string
	MandateID string
	EventID   string
	Action    string
	Note      string
	Rule      shadway.AutonomyRule
	By        string
	// EvalCase is the case JSON; see migration 0103 for its format.
	EvalCase json.RawMessage
}

// AutonomyFeedback is recorded feedback.
type AutonomyFeedback struct {
	ID          string
	OrgID       string
	Mode        string
	MandateID   string
	EventID     string
	Action      string
	Note        string
	Rule        shadway.AutonomyRule
	AmendmentID string
	EvalCaseID  string
	CreatedAt   time.Time
}

// RecordAutonomyFeedback stores feedback and its eval case in one
// transaction. A person's second feedback on the same event returns the first
// with created false.
func (s *Store) RecordAutonomyFeedback(ctx context.Context, f NewAutonomyFeedback) (AutonomyFeedback, bool, error) {
	rule, err := json.Marshal(f.Rule)
	if err != nil {
		return AutonomyFeedback{}, false, fmt.Errorf("storage: encode feedback rule: %w", err)
	}
	var (
		out     AutonomyFeedback
		created bool
	)
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.InsertAutonomyFeedback(ctx, sqlcgen.InsertAutonomyFeedbackParams{
			ID: ids.New("afb"), OrgID: f.OrgID, Mode: f.Mode, MandateID: f.MandateID, EventID: f.EventID,
			Action: f.Action, Note: strPtr(f.Note), Rule: rule, CreatedBy: f.By,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			row, err = q.GetAutonomyFeedbackByEvent(ctx, sqlcgen.GetAutonomyFeedbackByEventParams{EventID: f.EventID, CreatedBy: f.By})
			if err != nil {
				return fmt.Errorf("storage: reload feedback: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("storage: insert feedback: %w", err)
		} else {
			created = true
			if err := q.InsertAutonomyEvalCase(ctx, sqlcgen.InsertAutonomyEvalCaseParams{
				ID: ids.New("evc"), OrgID: f.OrgID, Mode: f.Mode, FeedbackID: row.ID, Kase: f.EvalCase,
			}); err != nil {
				return fmt.Errorf("storage: insert eval case: %w", err)
			}
		}
		evalCase, err := q.GetAutonomyEvalCaseByFeedback(ctx, row.ID)
		if err != nil {
			return fmt.Errorf("storage: read eval case: %w", err)
		}
		out, err = feedbackFromRow(row, evalCase.ID)
		return err
	})
	return out, created, err
}

// SetAutonomyFeedbackAmendment records the amendment that applied feedback's
// tightening rule.
func (s *Store) SetAutonomyFeedbackAmendment(ctx context.Context, id, amendmentID string) error {
	if err := s.q.SetAutonomyFeedbackAmendment(ctx, sqlcgen.SetAutonomyFeedbackAmendmentParams{ID: id, AmendmentID: &amendmentID}); err != nil {
		return fmt.Errorf("storage: link feedback amendment: %w", err)
	}
	return nil
}

func feedbackFromRow(row sqlcgen.AutonomyFeedback, evalCaseID string) (AutonomyFeedback, error) {
	var rule shadway.AutonomyRule
	if err := json.Unmarshal(row.Rule, &rule); err != nil {
		return AutonomyFeedback{}, fmt.Errorf("storage: decode feedback rule %s: %w", row.ID, err)
	}
	return AutonomyFeedback{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, MandateID: row.MandateID, EventID: row.EventID,
		Action: row.Action, Note: derefStr(row.Note), Rule: rule, AmendmentID: derefStr(row.AmendmentID),
		EvalCaseID: evalCaseID, CreatedAt: row.CreatedAt,
	}, nil
}

// ApprovalGroup is decided approvals of one action, counterparty and value
// band. Band is -1 for actions that move no money, then 0 (under 100.00), 1
// (under 1,000.00), 2 (under 10,000.00) and 3 (above).
type ApprovalGroup struct {
	Action       string
	Counterparty string
	Band         int
	Approved     int
	MaxAmount    int64
}

// CleanApprovalGroups groups recent clean approvals for autonomy suggestions:
// at least minCount approved as asked since since, and none rejected.
func (s *Store) CleanApprovalGroups(ctx context.Context, orgID, mode, mandateID string, since time.Time, minCount int) ([]ApprovalGroup, error) {
	rows, err := s.q.CleanApprovalGroups(ctx, sqlcgen.CleanApprovalGroupsParams{
		OrgID: orgID, Mode: mode, Since: since, MandateID: strPtr(mandateID), MinCount: int64(minCount),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: group clean approvals: %w", err)
	}
	out := make([]ApprovalGroup, len(rows))
	for i, row := range rows {
		out[i] = ApprovalGroup{
			Action: row.Action, Counterparty: row.Counterparty, Band: int(row.Band),
			Approved: int(row.Approved), MaxAmount: row.MaxAmount,
		}
	}
	return out, nil
}
