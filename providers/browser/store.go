package browser

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is the store's absence signal, mapped by the app adapter from
// its own storage sentinel.
var ErrNotFound = errors.New("browser: not found")

// RunRecord is one browser run as the provider sees it: the claim-time
// snapshots plus the runtime-maintained live state get_run reports. The store
// owns the brn_ RunID mint and everything about leases and steps — the channel
// never touches either.
type RunRecord struct {
	OperationID string
	TaskID      string
	RunID       string
	// RootOperationID is the public id ("op_...") of the operation row that owns
	// this run's durable lifecycle. Set by the store at claim time. It is what
	// the placement reports as the run's operation handle.
	RootOperationID string

	// ParentOperationID and OriginInvocationID are backend-owned origin context set
	// only when a live operation places this run as a child mid-flight (a call that
	// looks something up on the web). The channel reads them off the Execution and
	// the store writes them onto the child operation row, so the child's terminal
	// wake routes back to the parent operation. Both are empty for a top-level run.
	ParentOperationID  string
	OriginInvocationID string

	Status    string
	ErrorCode string

	Objective        string
	StartURL         string
	ProtectedAliases []string

	// Authority projection, captured from Execution.Authority at claim time.
	Prohibitions  []string
	MaxSpendMinor int64

	// Runtime-owned bounds snapshot; never model-authored.
	MaxSteps       int
	MaxMinutes     int
	AllowedDomains []string
	ViewportWidth  int
	ViewportHeight int

	// Live state the runtime maintains as the run progresses.
	StepsTaken      int
	CurrentURL      string
	ResultSummary   string
	ReplayAvailable bool

	RequestHash string
	CreatedAt   time.Time
}

// RunStore is the persistence port the channel drives. The app backs it with
// the durable run table; the conformance suite backs it with memory.
type RunStore interface {
	// GetRun reads one run by its operation id, or ErrNotFound.
	GetRun(ctx context.Context, operationID string) (RunRecord, error)
	// ClaimRun atomically inserts rec when its operation id is absent and
	// returns (rec-with-minted-RunID, true, nil); when present it returns the
	// surviving record and false, and inserts nothing.
	ClaimRun(ctx context.Context, rec RunRecord) (RunRecord, bool, error)
	// GetRunByID resolves the public brn_ handle, or ErrNotFound.
	GetRunByID(ctx context.Context, runID string) (RunRecord, error)
	// RequestCancel durably stamps a cancel request on a live run — exactly
	// once — and returns the run's current record either way. Canceling a
	// terminal run is a no-op, not an error.
	RequestCancel(ctx context.Context, operationID string) (RunRecord, error)
}
