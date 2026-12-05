package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Browser-step statuses and reconciliation verdicts. A step is claimed before
// its act is dispatched; executed means the vendor acknowledged it;
// indeterminate means the outcome is unknown (timeout, ambiguous 5xx) and the
// next observation must reconcile it; resolved is the resting state, carrying
// the verdict. An honest unknown stays unknown — a step is never marked
// applied because a screenshot failed to disprove it.
const (
	BrowserStepClaimed       = "claimed"
	BrowserStepExecuted      = "executed"
	BrowserStepResolved      = "resolved"
	BrowserStepIndeterminate = "indeterminate"

	BrowserStepApplied    = "applied"
	BrowserStepNotApplied = "not_applied"
	BrowserStepUnknown    = "unknown"
)

// BrowserRunStep is one claimed computer action. ActionParams holds the
// redacted argument record (typed text is stored as length/hash/class, URLs
// sanitized) — raw keystrokes never rest here.
type BrowserRunStep struct {
	RunOperationID   string
	StepIndex        int
	Status           string
	Resolution       string
	ActionKind       string
	ActionParams     []byte
	ModelRationale   string
	URLBefore        string
	URLAfter         string
	AuthorityVersion string
	Error            string
	ClaimedAt        time.Time
	ResolvedAt       *time.Time
}

// NewBrowserRunStep is the step captured at claim time, before dispatch. The
// index is derived by the store, not chosen by the caller.
type NewBrowserRunStep struct {
	ActionKind       string
	ActionParams     []byte
	ModelRationale   string
	URLBefore        string
	AuthorityVersion string
}

// ClaimBrowserRunStep records the next step under the run's row lock, fenced by
// the caller's lease token. The step index is derived from the run's
// steps_taken and the counter advances in the same transaction, so claiming —
// not succeeding — is what consumes the run's step budget, and the primary key
// can never collide. The run must still be live; claiming against a settled
// run is refused.
func (s *Store) ClaimBrowserRunStep(ctx context.Context, operationID, token string, n NewBrowserRunStep) (BrowserRunStep, error) {
	var out sqlcgen.BrowserRunStep
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		run, err := lockBrowserRun(ctx, q, operationID, token)
		if err != nil {
			return err
		}
		if BrowserRunTerminal(run.Status) {
			return fmt.Errorf("storage: claim step on settled browser run %s (%s)", operationID, run.Status)
		}
		params := n.ActionParams
		if len(params) == 0 {
			params = []byte(`{}`)
		}
		// A browser step's params are where a filled value would land in the clear.
		// A protected fill is a governed child action that materializes at the sink,
		// never a value written into this durable record; the guard enforces that.
		if err := s.checkDurable(ctx, "browser_step", params, []byte(n.ModelRationale), []byte(n.URLBefore)); err != nil {
			return err
		}
		out, err = q.InsertBrowserRunStep(ctx, sqlcgen.InsertBrowserRunStepParams{
			RunOperationID: operationID, StepIndex: run.StepsTaken,
			ActionKind: n.ActionKind, ActionParams: params,
			ModelRationale: n.ModelRationale, UrlBefore: n.URLBefore,
			AuthorityVersion: n.AuthorityVersion,
		})
		if err != nil {
			return fmt.Errorf("storage: insert browser run step %s/%d: %w", operationID, run.StepsTaken, err)
		}
		if err := q.UpdateBrowserRunStepsTaken(ctx, sqlcgen.UpdateBrowserRunStepsTakenParams{
			OperationID: operationID, StepsTaken: run.StepsTaken + 1,
		}); err != nil {
			return fmt.Errorf("storage: advance browser run steps %s: %w", operationID, err)
		}
		return nil
	})
	if err != nil {
		return BrowserRunStep{}, err
	}
	return browserRunStepFromRow(out), nil
}

// BrowserStepOutcome settles one step: its new status, the reconciliation
// verdict when it resolves, the observed URL after the act, and any error text.
type BrowserStepOutcome struct {
	Status     string
	Resolution string
	URLAfter   string
	Error      string
}

// SettleBrowserRunStep writes a step's outcome under the run's row lock, fenced
// by the caller's lease token.
func (s *Store) SettleBrowserRunStep(ctx context.Context, operationID, token string, stepIndex int, o BrowserStepOutcome) (BrowserRunStep, error) {
	var out sqlcgen.BrowserRunStep
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := lockBrowserRun(ctx, q, operationID, token); err != nil {
			return err
		}
		var err error
		out, err = q.SettleBrowserRunStep(ctx, sqlcgen.SettleBrowserRunStepParams{
			RunOperationID: operationID, StepIndex: int32(stepIndex),
			Status: o.Status, Resolution: o.Resolution,
			UrlAfter: o.URLAfter, Error: o.Error,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: settle browser run step %s/%d: %w", operationID, stepIndex, err)
		}
		return nil
	})
	if err != nil {
		return BrowserRunStep{}, err
	}
	return browserRunStepFromRow(out), nil
}

// GetLastUnresolvedBrowserRunStep returns the run's newest step still awaiting
// an outcome — what a takeover reconciles before driving further. ErrNotFound
// means every step is at rest.
func (s *Store) GetLastUnresolvedBrowserRunStep(ctx context.Context, operationID string) (BrowserRunStep, error) {
	row, err := s.q.GetLastUnresolvedBrowserRunStep(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BrowserRunStep{}, ErrNotFound
	}
	if err != nil {
		return BrowserRunStep{}, fmt.Errorf("storage: last unresolved step for %s: %w", operationID, err)
	}
	return browserRunStepFromRow(row), nil
}

// ListBrowserRunSteps lists a run's steps in claim order.
func (s *Store) ListBrowserRunSteps(ctx context.Context, operationID string) ([]BrowserRunStep, error) {
	rows, err := s.q.ListBrowserRunSteps(ctx, operationID)
	if err != nil {
		return nil, fmt.Errorf("storage: list browser run steps %s: %w", operationID, err)
	}
	out := make([]BrowserRunStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, browserRunStepFromRow(row))
	}
	return out, nil
}

func browserRunStepFromRow(row sqlcgen.BrowserRunStep) BrowserRunStep {
	return BrowserRunStep{
		RunOperationID: row.RunOperationID, StepIndex: int(row.StepIndex),
		Status: row.Status, Resolution: row.Resolution,
		ActionKind: row.ActionKind, ActionParams: row.ActionParams,
		ModelRationale: row.ModelRationale,
		URLBefore:      row.UrlBefore, URLAfter: row.UrlAfter,
		AuthorityVersion: row.AuthorityVersion, Error: row.Error,
		ClaimedAt: row.ClaimedAt, ResolvedAt: row.ResolvedAt,
	}
}
