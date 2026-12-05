package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Browser-run statuses. queued is written at claim; starting means a runner
// owns the run and is opening the vendor session; running means the loop is
// driving it; the rest are terminal. waiting_input is terminal in v1 — a
// follow-up needs a new run. Transitions are monotonic: a delayed or duplicate
// write can never regress a run that already settled.
const (
	BrowserRunQueued        = "queued"
	BrowserRunStarting      = "starting"
	BrowserRunRunning       = "running"
	BrowserRunWaitingInput  = "waiting_input"
	BrowserRunCompleted     = "completed"
	BrowserRunFailed        = "failed"
	BrowserRunCanceled      = "canceled"
	BrowserRunIndeterminate = "indeterminate"
)

// ErrLeaseLost is returned by every fenced browser-run mutation whose lease
// token no longer matches the row: another runner took the run over. The caller
// must stop mutating immediately — the successor owns reconciliation.
var ErrLeaseLost = errors.New("storage: browser run lease lost")

// browserRunRank orders the run lifecycle so a promotion only ever advances.
// The terminal states share the top rank: whichever lands first wins.
func browserRunRank(status string) int {
	switch status {
	case BrowserRunQueued:
		return 0
	case BrowserRunStarting:
		return 1
	case BrowserRunRunning:
		return 2
	case BrowserRunWaitingInput, BrowserRunCompleted, BrowserRunFailed,
		BrowserRunCanceled, BrowserRunIndeterminate:
		return 3
	default:
		return -1
	}
}

// BrowserRunTerminal reports whether a status is a resting state no write can
// leave.
func BrowserRunTerminal(status string) bool {
	return browserRunRank(status) == 3
}

// BrowserRun is one browser.run record: the claim-time snapshots (objective,
// authority projection, runtime bounds, reasoning model) plus the runner-owned
// live state.
type BrowserRun struct {
	OperationID      string
	ID               string
	OrgID            string
	Mode             string
	TaskID           string
	AgentID          string
	Status           string
	ErrorCode        string
	Objective        string
	StartURL         string
	ProtectedAliases []string
	CurrentURL       string
	ResultSummary    string
	Prohibitions     []string
	MaxSpendMinor    int64
	MaxSteps         int
	MaxMinutes       int
	AllowedDomains   []string
	ViewportWidth    int
	ViewportHeight   int
	Model            string
	StepsTaken       int
	Sensitive        bool
	// Masked: the page was drawn with private values hidden (element-ref
	// driver only), so a sensitive run may still be watched.
	Masked    bool
	PageTitle string
	// HeldUntil is set while a finished run's session is held open for the
	// job's next browser step.
	HeldUntil *time.Time
	// SessionCount advances each time the run moves to a new vendor session.
	SessionCount      int
	ProviderSessionID string
	SessionReplayRef  string
	SessionSeconds    int
	RequestHash       string
	LeaseToken        string
	LeaseExpiresAt    *time.Time
	CancelRequestedAt *time.Time
	WakeEmittedAt     *time.Time
	StartedAt         *time.Time
	FinishedAt        *time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
	// RootOperationID links this run to its operation row when the operation
	// runtime drives it. Empty for legacy runs the browser sweep still owns.
	RootOperationID string
}

// NewBrowserRun is the run captured at claim time. The brn_ id is minted here;
// everything else is a snapshot the runner and the model may read but never
// rewrite.
type NewBrowserRun struct {
	OperationID      string
	OrgID            string
	Mode             string
	TaskID           string
	AgentID          string
	Objective        string
	StartURL         string
	ProtectedAliases []string
	Prohibitions     []string
	MaxSpendMinor    int64
	MaxSteps         int
	MaxMinutes       int
	AllowedDomains   []string
	ViewportWidth    int
	ViewportHeight   int
	Model            string
	RequestHash      string
	// ParentOperationID and OriginInvocationID link a run placed as a child of a live
	// operation back to its parent and the invocation that placed it. Empty for a
	// top-level run; written onto the operation row so the child's wake folds into
	// the parent.
	ParentOperationID  string
	OriginInvocationID string
}

// ClaimBrowserRun inserts the run record when its operation id is absent and
// returns the surviving row either way, plus whether this call inserted it.
// The caller whose insert took the row placed the run; a replay gets the
// original record back and creates nothing.
func (s *Store) ClaimBrowserRun(ctx context.Context, n NewBrowserRun) (BrowserRun, bool, error) {
	prohibitions, err := marshalStrings(n.Prohibitions)
	if err != nil {
		return BrowserRun{}, false, fmt.Errorf("storage: claim browser run %s: %w", n.OperationID, err)
	}
	domains, err := marshalStrings(n.AllowedDomains)
	if err != nil {
		return BrowserRun{}, false, fmt.Errorf("storage: claim browser run %s: %w", n.OperationID, err)
	}
	protectedAliases, err := marshalStrings(n.ProtectedAliases)
	if err != nil {
		return BrowserRun{}, false, fmt.Errorf("storage: claim browser run %s protected aliases: %w", n.OperationID, err)
	}
	row, err := s.q.ClaimBrowserRun(ctx, sqlcgen.ClaimBrowserRunParams{
		OperationID: n.OperationID, ID: ids.New("brn"), OrgID: n.OrgID, Mode: n.Mode,
		TaskID: strPtr(n.TaskID), AgentID: strPtr(n.AgentID),
		Objective: n.Objective, StartUrl: n.StartURL, ProtectedAliases: protectedAliases,
		Prohibitions: prohibitions, MaxSpendMinor: n.MaxSpendMinor,
		MaxSteps: int32(n.MaxSteps), MaxMinutes: int32(n.MaxMinutes),
		AllowedDomains: domains, ViewportWidth: int32(n.ViewportWidth), ViewportHeight: int32(n.ViewportHeight),
		Model: n.Model, RequestHash: n.RequestHash,
	})
	if err != nil {
		return BrowserRun{}, false, fmt.Errorf("storage: claim browser run %s: %w", n.OperationID, err)
	}
	return browserRunFromRow(browserRunRowBase(row)), row.Inserted, nil
}

// ClaimBrowserRunWithOperation places a browser run and its owning operation row
// in one transaction, linked by root_operation_id, so the operation runner drives
// the run and the legacy sweep skips it. Both rows key off the same execution key
// (the browser run's operation_id), so a placement replay returns the originals
// and moves no counter. bounds is the operation's runtime bounds snapshot;
// maxOpenPerMandate <= 0 is uncapped. The returned bool is true only for the
// caller whose insert placed the run.
func (s *Store) ClaimBrowserRunWithOperation(ctx context.Context, n NewBrowserRun, mandateID string, bounds []byte, maxOpenPerMandate int) (BrowserRun, Operation, bool, error) {
	prohibitions, err := marshalStrings(n.Prohibitions)
	if err != nil {
		return BrowserRun{}, Operation{}, false, fmt.Errorf("storage: claim browser run+op %s: %w", n.OperationID, err)
	}
	domains, err := marshalStrings(n.AllowedDomains)
	if err != nil {
		return BrowserRun{}, Operation{}, false, fmt.Errorf("storage: claim browser run+op %s: %w", n.OperationID, err)
	}
	// A run placed as a durable operation carries the same protected alias
	// allowlist as one placed the legacy way. Leaving it unset would send SQL NULL
	// rather than the column's empty-list default, and a run that did insert would
	// silently have no aliases to disclose.
	protectedAliases, err := marshalStrings(n.ProtectedAliases)
	if err != nil {
		return BrowserRun{}, Operation{}, false, fmt.Errorf("storage: claim browser run+op %s protected aliases: %w", n.OperationID, err)
	}
	if len(bounds) == 0 {
		bounds = []byte("{}")
	}
	cap32 := int32(2147483647)
	if maxOpenPerMandate > 0 {
		cap32 = int32(maxOpenPerMandate)
	}

	var (
		opRow  sqlcgen.Operation
		brRow  sqlcgen.BrowserRun
		placed bool
	)
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		claimed, err := q.ClaimOperation(ctx, sqlcgen.ClaimOperationParams{
			ID: ids.New("op"), ExecutionKey: n.OperationID, OrgID: n.OrgID, Mode: n.Mode,
			TaskID: strPtr(n.TaskID), MandateID: strPtr(mandateID), AgentID: strPtr(n.AgentID),
			Kind: "browser.run", RunMode: RunModeLoop, Status: OpQueued, Objective: n.Objective,
			Prohibitions: prohibitions, MaxSpendMinor: n.MaxSpendMinor, Bounds: bounds,
			RequestHash:       n.RequestHash,
			ParentOperationID: strPtrOrNil(n.ParentOperationID), OriginInvocationID: strPtrOrNil(n.OriginInvocationID),
		})
		if err != nil {
			return fmt.Errorf("storage: claim operation for run %s: %w", n.OperationID, err)
		}
		placed = claimed.Inserted
		opRow = operationBaseFromClaim(claimed)
		if placed && mandateID != "" {
			if err := q.SeedMandateUsage(ctx, mandateID); err != nil {
				return fmt.Errorf("storage: seed mandate usage %s: %w", mandateID, err)
			}
			affected, err := q.IncrementOpenOperations(ctx, sqlcgen.IncrementOpenOperationsParams{MandateID: mandateID, Cap: cap32})
			if err != nil {
				return fmt.Errorf("storage: raise open operations %s: %w", mandateID, err)
			}
			if affected == 0 {
				return ErrOperationLimit
			}
		}

		run, err := q.ClaimBrowserRun(ctx, sqlcgen.ClaimBrowserRunParams{
			OperationID: n.OperationID, ID: ids.New("brn"), OrgID: n.OrgID, Mode: n.Mode,
			TaskID: strPtr(n.TaskID), AgentID: strPtr(n.AgentID),
			Objective: n.Objective, StartUrl: n.StartURL, ProtectedAliases: protectedAliases,
			Prohibitions: prohibitions, MaxSpendMinor: n.MaxSpendMinor,
			MaxSteps: int32(n.MaxSteps), MaxMinutes: int32(n.MaxMinutes),
			AllowedDomains: domains, ViewportWidth: int32(n.ViewportWidth), ViewportHeight: int32(n.ViewportHeight),
			Model: n.Model, RequestHash: n.RequestHash,
		})
		if err != nil {
			return fmt.Errorf("storage: claim browser run %s: %w", n.OperationID, err)
		}
		brRow = browserRunRowBase(run)
		if placed {
			if err := q.SetBrowserRunRootOperation(ctx, sqlcgen.SetBrowserRunRootOperationParams{
				OperationID: n.OperationID, RootOperationID: strPtr(opRow.ID),
			}); err != nil {
				return fmt.Errorf("storage: link browser run to operation %s: %w", n.OperationID, err)
			}
		}
		return nil
	})
	if err != nil {
		return BrowserRun{}, Operation{}, false, err
	}
	return browserRunFromRow(brRow), operationFromRow(opRow), placed, nil
}

// MirrorBrowserRunSession projects an operation-driven run's session state onto
// its browser_runs row for the public view. Unfenced because the operation lease
// already guarantees a single writer.
func (s *Store) MirrorBrowserRunSession(ctx context.Context, execKey string, u BrowserRunUpdate, stepsTaken int) error {
	var started, finished *time.Time
	started = u.StartedAt
	finished = u.FinishedAt
	if err := s.q.MirrorBrowserRunSession(ctx, sqlcgen.MirrorBrowserRunSessionParams{
		OperationID: execKey, Status: u.Status, CurrentUrl: u.CurrentURL, ResultSummary: u.ResultSummary,
		ProviderSessionID: u.ProviderSessionID, SessionReplayRef: u.SessionReplayRef,
		StepsTaken: int32(stepsTaken), StartedAt: started, FinishedAt: finished,
		SessionSeconds: int32(u.SessionSeconds), ErrorCode: u.ErrorCode,
		PageTitle: u.PageTitle, Masked: u.Masked,
	}); err != nil {
		return fmt.Errorf("storage: mirror browser run session %s: %w", execKey, err)
	}
	return nil
}

// GetBrowserRun reads one run by its operation id.
func (s *Store) GetBrowserRun(ctx context.Context, operationID string) (BrowserRun, error) {
	row, err := s.q.GetBrowserRun(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BrowserRun{}, ErrNotFound
	}
	if err != nil {
		return BrowserRun{}, fmt.Errorf("storage: get browser run %s: %w", operationID, err)
	}
	return browserRunFromRow(row), nil
}

// GetBrowserRunByID resolves the public brn_ handle — the get_run/cancel_run
// ownership checks, the signal correlator, and the public API all read it.
func (s *Store) GetBrowserRunByID(ctx context.Context, id string) (BrowserRun, error) {
	row, err := s.q.GetBrowserRunByID(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return BrowserRun{}, ErrNotFound
	}
	if err != nil {
		return BrowserRun{}, fmt.Errorf("storage: get browser run by id %s: %w", id, err)
	}
	return browserRunFromRow(row), nil
}

// ListBrowserRunsByTask lists a task's runs, newest first.
func (s *Store) ListBrowserRunsByTask(ctx context.Context, orgID, mode, taskID string) ([]BrowserRun, error) {
	rows, err := s.q.ListBrowserRunsByTask(ctx, sqlcgen.ListBrowserRunsByTaskParams{
		OrgID: orgID, Mode: mode, TaskID: strPtr(taskID),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list browser runs for task %s: %w", taskID, err)
	}
	out := make([]BrowserRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, browserRunFromRow(row))
	}
	return out, nil
}

// ListBrowserRunsByMandate lists up to limit runs a mandate placed, newest
// first, within a tenant scope, strictly after the (afterCreated, afterID)
// position when one is given.
func (s *Store) ListBrowserRunsByMandate(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]BrowserRun, error) {
	rows, err := s.q.ListBrowserRunsByMandate(ctx, sqlcgen.ListBrowserRunsByMandateParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, RowLimit: limit,
		AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list browser runs for mandate %s: %w", mandateID, err)
	}
	out := make([]BrowserRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, browserRunFromRow(row))
	}
	return out, nil
}

// LeaseBrowserRuns claims up to limit runs for one runner pass: queued work
// (bounded by the per-org in-flight cap, 0 = uncapped), in-flight runs whose
// lease expired before now, and settled runs whose task-wake signal was never
// emitted. Every returned run carries token as its fence.
func (s *Store) LeaseBrowserRuns(ctx context.Context, token string, until, now time.Time, orgCap, limit int) ([]BrowserRun, error) {
	rows, err := s.q.LeaseBrowserRuns(ctx, sqlcgen.LeaseBrowserRunsParams{
		LeaseToken: token, LeaseUntil: &until, Now: &now,
		OrgCap: int32(orgCap), BatchLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: lease browser runs: %w", err)
	}
	out := make([]BrowserRun, 0, len(rows))
	for _, row := range rows {
		out = append(out, browserRunFromRow(row))
	}
	return out, nil
}

// RenewBrowserRunLease extends a lease the caller still holds. A token that no
// longer matches yields ErrLeaseLost: the holder must stop mutating and abandon
// its in-flight work to the successor.
func (s *Store) RenewBrowserRunLease(ctx context.Context, operationID, token string, until time.Time) error {
	if token == "" {
		return ErrLeaseLost
	}
	n, err := s.q.RenewBrowserRunLease(ctx, sqlcgen.RenewBrowserRunLeaseParams{
		OperationID: operationID, LeaseToken: token, LeaseExpiresAt: &until,
	})
	if err != nil {
		return fmt.Errorf("storage: renew browser run lease %s: %w", operationID, err)
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// BrowserRunUpdate is the mutable outcome a fenced advance writes. Status only
// ever advances (monotonic rank); string fields are recorded when non-empty;
// StartedAt/FinishedAt are adopted once and never overwritten; SessionSeconds
// is recorded when positive.
type BrowserRunUpdate struct {
	Status            string
	ErrorCode         string
	CurrentURL        string
	ResultSummary     string
	ProviderSessionID string
	SessionReplayRef  string
	SessionSeconds    int
	StartedAt         *time.Time
	FinishedAt        *time.Time
	// PageTitle is recorded when non-empty; Masked only ever turns on. Both
	// are written by MirrorBrowserRunSession only.
	PageTitle string
	Masked    bool
}

// AdvanceBrowserRun applies an outcome under the run's row lock, fenced by the
// caller's lease token and monotonic in status. A token that no longer matches
// yields ErrLeaseLost before anything is written.
func (s *Store) AdvanceBrowserRun(ctx context.Context, operationID, token string, u BrowserRunUpdate) (BrowserRun, error) {
	var out sqlcgen.BrowserRun
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := lockBrowserRun(ctx, q, operationID, token)
		if err != nil {
			return err
		}
		status := cur.Status
		if u.Status != "" && browserRunRank(u.Status) > browserRunRank(cur.Status) {
			status = u.Status
		}
		params := sqlcgen.UpdateBrowserRunParams{
			OperationID: operationID, Status: status,
			ErrorCode:         pick(u.ErrorCode, cur.ErrorCode),
			CurrentUrl:        pick(u.CurrentURL, cur.CurrentUrl),
			ResultSummary:     pick(u.ResultSummary, cur.ResultSummary),
			ProviderSessionID: pick(u.ProviderSessionID, cur.ProviderSessionID),
			SessionReplayRef:  pick(u.SessionReplayRef, cur.SessionReplayRef),
			SessionSeconds:    cur.SessionSeconds,
			StartedAt:         cur.StartedAt,
			FinishedAt:        cur.FinishedAt,
		}
		if u.SessionSeconds > 0 {
			params.SessionSeconds = int32(u.SessionSeconds)
		}
		if cur.StartedAt == nil {
			params.StartedAt = u.StartedAt
		}
		if cur.FinishedAt == nil {
			params.FinishedAt = u.FinishedAt
		}
		out, err = q.UpdateBrowserRun(ctx, params)
		if err != nil {
			return fmt.Errorf("storage: update browser run %s: %w", operationID, err)
		}
		return nil
	})
	if err != nil {
		return BrowserRun{}, err
	}
	return browserRunFromRow(out), nil
}

// RequestBrowserRunCancel stamps the cancel request exactly once and returns
// the run. A run that already settled is returned untouched — cancellation of
// a finished run is a no-op, not an error.
func (s *Store) RequestBrowserRunCancel(ctx context.Context, operationID string) (BrowserRun, error) {
	row, err := s.q.RequestBrowserRunCancel(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Either the run does not exist or it is already terminal; read to tell.
		return s.GetBrowserRun(ctx, operationID)
	}
	if err != nil {
		return BrowserRun{}, fmt.Errorf("storage: request browser run cancel %s: %w", operationID, err)
	}
	return browserRunFromRow(row), nil
}

// MarkBrowserRunWakeEmitted records that the run's terminal signal was routed.
// It is idempotent for the holder: a wake already marked returns nil; zero rows
// with the wake still unmarked means the fence is lost.
func (s *Store) MarkBrowserRunWakeEmitted(ctx context.Context, operationID, token string) error {
	if token == "" {
		return ErrLeaseLost
	}
	n, err := s.q.MarkBrowserRunWakeEmitted(ctx, sqlcgen.MarkBrowserRunWakeEmittedParams{
		OperationID: operationID, LeaseToken: token,
	})
	if err != nil {
		return fmt.Errorf("storage: mark browser run wake emitted %s: %w", operationID, err)
	}
	if n > 0 {
		return nil
	}
	cur, err := s.GetBrowserRun(ctx, operationID)
	if err != nil {
		return err
	}
	if cur.WakeEmittedAt != nil {
		return nil
	}
	return ErrLeaseLost
}

// MarkBrowserRunSensitive stamps the run's durable sensitive state, fenced by
// the caller's lease. The bit is sticky — never cleared — so a takeover
// inherits it: once a protected value has been materialized into the page, raw
// screenshots stay off for the rest of the run's life, whoever drives it. The
// write is idempotent for the holder; zero rows means the fence is lost.
func (s *Store) MarkBrowserRunSensitive(ctx context.Context, operationID, token string) error {
	if token == "" {
		return ErrLeaseLost
	}
	n, err := s.q.MarkBrowserRunSensitive(ctx, sqlcgen.MarkBrowserRunSensitiveParams{
		OperationID: operationID, LeaseToken: token,
	})
	if err != nil {
		return fmt.Errorf("storage: mark browser run sensitive %s: %w", operationID, err)
	}
	if n == 0 {
		return ErrLeaseLost
	}
	return nil
}

// MarkOperationBrowserRunSensitive stamps an operation-driven run sensitive
// before a protected value reaches its page. Unfenced by design: see the
// query. A missing row is an error, since the caller is about to disclose.
func (s *Store) MarkOperationBrowserRunSensitive(ctx context.Context, operationID string) error {
	n, err := s.q.MarkOperationBrowserRunSensitive(ctx, operationID)
	if err != nil {
		return fmt.Errorf("storage: mark browser run sensitive %s: %w", operationID, err)
	}
	if n == 0 {
		return fmt.Errorf("storage: mark browser run sensitive %s: %w", operationID, ErrNotFound)
	}
	return nil
}

// lockBrowserRun locks the run row and verifies the caller's fence. Token
// equality is the whole check: a takeover always rewrites the token, so a
// matching token proves no successor exists even if the lease clock expired.
// An empty token is refused outright — a fresh row's stored token is empty, so
// accepting it would let an unleased caller mutate the run without a fence.
func lockBrowserRun(ctx context.Context, q *sqlcgen.Queries, operationID, token string) (sqlcgen.BrowserRun, error) {
	if token == "" {
		return sqlcgen.BrowserRun{}, ErrLeaseLost
	}
	cur, err := q.GetBrowserRunForUpdate(ctx, operationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlcgen.BrowserRun{}, ErrNotFound
	}
	if err != nil {
		return sqlcgen.BrowserRun{}, fmt.Errorf("storage: lock browser run %s: %w", operationID, err)
	}
	if cur.LeaseToken != token {
		return sqlcgen.BrowserRun{}, ErrLeaseLost
	}
	return cur, nil
}

// pick keeps cur unless next is non-empty.
func pick(next, cur string) string {
	if next != "" {
		return next
	}
	return cur
}

// marshalStrings renders a string slice to its jsonb column value; nil becomes
// the empty array so the column's shape is uniform.
func marshalStrings(vals []string) ([]byte, error) {
	if vals == nil {
		vals = []string{}
	}
	return json.Marshal(vals)
}

func unmarshalStrings(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func browserRunFromRow(row sqlcgen.BrowserRun) BrowserRun {
	return BrowserRun{
		OperationID: row.OperationID, ID: row.ID, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: derefStr(row.TaskID), AgentID: derefStr(row.AgentID),
		Status: row.Status, ErrorCode: row.ErrorCode,
		Objective: row.Objective, StartURL: row.StartUrl,
		ProtectedAliases: unmarshalStrings(row.ProtectedAliases),
		CurrentURL:       row.CurrentUrl, ResultSummary: row.ResultSummary,
		Prohibitions:  unmarshalStrings(row.Prohibitions),
		MaxSpendMinor: row.MaxSpendMinor,
		MaxSteps:      int(row.MaxSteps), MaxMinutes: int(row.MaxMinutes),
		AllowedDomains: unmarshalStrings(row.AllowedDomains),
		ViewportWidth:  int(row.ViewportWidth), ViewportHeight: int(row.ViewportHeight),
		Model: row.Model, StepsTaken: int(row.StepsTaken), Sensitive: row.Sensitive,
		Masked: row.Masked, PageTitle: row.PageTitle, SessionCount: int(row.SessionCount), HeldUntil: row.HeldUntil,
		ProviderSessionID: row.ProviderSessionID, SessionReplayRef: row.SessionReplayRef,
		SessionSeconds: int(row.SessionSeconds), RequestHash: row.RequestHash,
		LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		CancelRequestedAt: row.CancelRequestedAt, WakeEmittedAt: row.WakeEmittedAt,
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		RootOperationID: derefStr(row.RootOperationID),
	}
}

// browserRunRowBase strips ClaimBrowserRunRow's trailing inserted flag so one
// mapper serves every query shape.
func browserRunRowBase(row sqlcgen.ClaimBrowserRunRow) sqlcgen.BrowserRun {
	return sqlcgen.BrowserRun{
		OperationID: row.OperationID, ID: row.ID, OrgID: row.OrgID, Mode: row.Mode,
		TaskID: row.TaskID, AgentID: row.AgentID,
		Status: row.Status, ErrorCode: row.ErrorCode,
		Objective: row.Objective, StartUrl: row.StartUrl,
		ProtectedAliases: row.ProtectedAliases,
		CurrentUrl:       row.CurrentUrl, ResultSummary: row.ResultSummary,
		Prohibitions:  row.Prohibitions,
		MaxSpendMinor: row.MaxSpendMinor,
		MaxSteps:      row.MaxSteps, MaxMinutes: row.MaxMinutes,
		AllowedDomains: row.AllowedDomains,
		ViewportWidth:  row.ViewportWidth, ViewportHeight: row.ViewportHeight,
		Model: row.Model, StepsTaken: row.StepsTaken, Sensitive: row.Sensitive,
		Masked: row.Masked, PageTitle: row.PageTitle, SessionCount: row.SessionCount, HeldUntil: row.HeldUntil,
		ProviderSessionID: row.ProviderSessionID, SessionReplayRef: row.SessionReplayRef,
		SessionSeconds: row.SessionSeconds, RequestHash: row.RequestHash,
		LeaseToken: row.LeaseToken, LeaseExpiresAt: row.LeaseExpiresAt,
		CancelRequestedAt: row.CancelRequestedAt, WakeEmittedAt: row.WakeEmittedAt,
		StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		RootOperationID: row.RootOperationID,
	}
}
