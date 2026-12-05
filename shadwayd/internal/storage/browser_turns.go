package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// BrowserTurnFailure is one browsing turn whose answer could not be acted
// on, by shape: how it stopped and what it used. Never the answer's text.
type BrowserTurnFailure struct {
	RunID           string
	OrgID           string
	Mode            string
	Reason          string
	StopReason      string
	ToolCalls       int
	OutputTokens    *int64
	ReasoningTokens *int64
	Model           string
	Provider        string
}

// BrowserCapture is page text the browsing agent saved for its result.
type BrowserCapture struct {
	ID        string
	Seq       int
	Label     string
	URL       string
	Text      string
	CreatedAt time.Time
}

// HeldBrowserSession is a finished run's still-open session, taken over by a
// new run in the same task.
type HeldBrowserSession struct {
	FromOperationID string
	SessionID       string
	CurrentURL      string
	StartedAt       *time.Time
}

// RecordBrowserTurnFailure saves a failed turn's shape.
func (s *Store) RecordBrowserTurnFailure(ctx context.Context, f BrowserTurnFailure) error {
	if err := s.q.RecordBrowserTurnFailure(ctx, sqlcgen.RecordBrowserTurnFailureParams{
		RunID: f.RunID, OrgID: f.OrgID, Mode: f.Mode, Reason: f.Reason, StopReason: f.StopReason,
		ToolCalls: int32(f.ToolCalls), OutputTokens: narrow32(f.OutputTokens), ReasoningTokens: narrow32(f.ReasoningTokens),
		Model: f.Model, Provider: f.Provider,
	}); err != nil {
		return fmt.Errorf("storage: record browser turn failure %s: %w", f.RunID, err)
	}
	return nil
}

// ListBrowserTurnFailures lists a run's failed turns, oldest first.
func (s *Store) ListBrowserTurnFailures(ctx context.Context, runID string) ([]BrowserTurnFailure, error) {
	rows, err := s.q.ListBrowserTurnFailures(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser turn failures %s: %w", runID, err)
	}
	out := make([]BrowserTurnFailure, len(rows))
	for i, r := range rows {
		out[i] = BrowserTurnFailure{
			RunID: r.RunID, OrgID: r.OrgID, Mode: r.Mode, Reason: r.Reason, StopReason: r.StopReason,
			ToolCalls: int(r.ToolCalls), OutputTokens: widen64(r.OutputTokens), ReasoningTokens: widen64(r.ReasoningTokens),
			Model: r.Model, Provider: r.Provider,
		}
	}
	return out, nil
}

// InsertBrowserCapture saves page text as the run's next capture.
func (s *Store) InsertBrowserCapture(ctx context.Context, run BrowserRun, label, url, text string) (BrowserCapture, error) {
	row, err := s.q.InsertBrowserCapture(ctx, sqlcgen.InsertBrowserCaptureParams{
		ID: ids.New("bcp"), RunID: run.ID, OrgID: run.OrgID, Mode: run.Mode, Label: label, Url: url, Text: text,
	})
	if err != nil {
		return BrowserCapture{}, fmt.Errorf("storage: insert browser capture %s: %w", run.ID, err)
	}
	return captureFromRow(row), nil
}

// ListBrowserCaptures lists a run's captures in order.
func (s *Store) ListBrowserCaptures(ctx context.Context, runID string) ([]BrowserCapture, error) {
	rows, err := s.q.ListBrowserCaptures(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser captures %s: %w", runID, err)
	}
	out := make([]BrowserCapture, len(rows))
	for i, r := range rows {
		out[i] = captureFromRow(r)
	}
	return out, nil
}

// HoldBrowserSession keeps a finished run's session open until until.
func (s *Store) HoldBrowserSession(ctx context.Context, operationID string, until time.Time) error {
	if err := s.q.HoldBrowserSession(ctx, sqlcgen.HoldBrowserSessionParams{OperationID: operationID, HeldUntil: &until}); err != nil {
		return fmt.Errorf("storage: hold browser session %s: %w", operationID, err)
	}
	return nil
}

// TakeHeldBrowserSession hands the newest still-held session in taskID to the
// run taker, or returns ErrNotFound when there is none.
func (s *Store) TakeHeldBrowserSession(ctx context.Context, taskID, taker string, now time.Time) (HeldBrowserSession, error) {
	row, err := s.q.TakeHeldBrowserSession(ctx, sqlcgen.TakeHeldBrowserSessionParams{TaskID: &taskID, Taker: taker, Now: &now})
	if errors.Is(err, pgx.ErrNoRows) {
		return HeldBrowserSession{}, ErrNotFound
	}
	if err != nil {
		return HeldBrowserSession{}, fmt.Errorf("storage: take held browser session %s: %w", taskID, err)
	}
	return HeldBrowserSession{
		FromOperationID: row.OperationID, SessionID: row.ProviderSessionID,
		CurrentURL: row.CurrentUrl, StartedAt: row.StartedAt,
	}, nil
}

// ExpiredBrowserHolds claims up to limit holds that have passed and returns
// their sessions, for release.
func (s *Store) ExpiredBrowserHolds(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.q.ExpiredBrowserHolds(ctx, sqlcgen.ExpiredBrowserHoldsParams{Now: &now, RowLimit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("storage: expired browser holds: %w", err)
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.ProviderSessionID != "" {
			out = append(out, r.ProviderSessionID)
		}
	}
	return out, nil
}

func captureFromRow(r sqlcgen.BrowserCapture) BrowserCapture {
	return BrowserCapture{ID: r.ID, Seq: int(r.Seq), Label: r.Label, URL: r.Url, Text: r.Text, CreatedAt: r.CreatedAt}
}

// narrow32 carries an optional count into an int column.
func narrow32(n *int64) *int32 {
	if n == nil {
		return nil
	}
	v := int32(min(*n, 1<<31-1))
	return &v
}

func widen64(n *int32) *int64 {
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}
