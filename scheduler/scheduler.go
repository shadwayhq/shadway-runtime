// Package scheduler owns Shadway's durable execution context.
//
// It wraps DBOS Transact, which checkpoints every workflow and step to a
// database (Postgres or SQLite). When a process crashes or is redeployed,
// [Runtime.Start] resumes each workflow that was in flight from its last
// completed step: no completed step re-runs, and no in-flight task is lost.
// A long-lived task therefore survives restarts and multi-week waits without
// holding a process or a connection open.
//
// # Determinism contract
//
// A task is written as a DBOS workflow. A workflow function MUST be a
// deterministic function of its input and the results of its steps. On recovery
// DBOS re-executes the workflow body but replays recorded step results rather
// than re-running the steps, so any nondeterminism in the body makes recovery
// diverge from the original run.
//
// Concretely, within a workflow body:
//
//   - Every side effect (network call, database write, SMS, file access) MUST run
//     inside a step (dbos.RunAsStep). The body itself performs no I/O.
//   - Reading the wall clock, generating randomness, iterating a map to choose a
//     branch, and reading mutable package-level state are all forbidden in the
//     body. If such a value is needed, produce it inside a step and return it, so
//     DBOS records and replays it.
//   - A message topic passed to dbos.Recv or [Runtime.Wake] MUST be derived
//     deterministically from the task (for example from its workflow ID), so that
//     a waker and the workflow compute the same topic independently.
//
// # Ownership
//
// This package owns the context lifecycle (construct, launch, shut down) and the
// global-concurrency queue. Workflow authors call the DBOS primitives
// (dbos.RunAsStep, dbos.Sleep, dbos.Recv) directly inside their bodies, and
// register and start workflows with dbos.RegisterWorkflow and dbos.RunWorkflow
// against [Runtime.DBOS]. Those primitives are generic and per-call; wrapping
// them here would add indirection without adding safety.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

// DefaultShutdownTimeout is the drain window [Runtime.Stop] uses when
// [Config.ShutdownTimeout] is zero. It is long enough for an in-flight step to
// finish and checkpoint, and short enough not to stall a redeploy behind a stuck
// task.
const DefaultShutdownTimeout = 10 * time.Second

// Config configures a [Runtime]. It exposes only the DBOS settings the
// application needs, so that standing up a runtime does not require
// understanding DBOS itself.
type Config struct {
	// AppName identifies this application to DBOS and namespaces its workflows in
	// the system database. Required; New returns an error if it is empty.
	AppName string

	// AppVersion pins the code version. During a rolling deploy DBOS resumes a
	// workflow only on a process whose version matches the one that started it;
	// bumping AppVersion when workflow code changes incompatibly prevents a new
	// binary from resuming a task whose code shape it no longer matches.
	// Optional but recommended in production.
	AppVersion string

	// SystemDatabaseURL is the connection string for the database in which DBOS
	// checkpoints workflow and step state. It accepts a Postgres URL
	// ("postgres://...") or a SQLite URL ("sqlite:/abs/path.db",
	// "sqlite:relative.db", or "sqlite::memory:"). Keep this database separate
	// from the application's own schema so that migrations and load on one cannot
	// affect the other. Required; New returns an error if it is empty.
	SystemDatabaseURL string

	// ShutdownTimeout is the drain window applied by Stop. A value <= 0 selects
	// DefaultShutdownTimeout.
	ShutdownTimeout time.Duration

	// Logger receives the engine's structured logs. Nil selects the DBOS default
	// logger.
	Logger *slog.Logger

	// ConfigureDBOS, when set, adjusts the DBOS configuration just before the
	// context is built. It exists for settings this package does not model,
	// chiefly a caller-sized SystemDBPool: DBOS otherwise opens a fixed
	// 20-connection pool, which a small database cannot afford per process.
	// DBOS closes a supplied pool on Stop.
	ConfigureDBOS func(*dbos.Config)
}

// Runtime owns a DBOS execution context for its entire lifetime.
//
// Lifecycle, which MUST be followed in order:
//
//  1. Construct the runtime with [New]. New opens the system-database connection
//     and runs DBOS's migrations, so it performs I/O and can block or fail; it
//     honors the deadline of the context passed to New.
//  2. Register every workflow with dbos.RegisterWorkflow against [Runtime.DBOS].
//     All registration MUST complete before Start, because Start resumes
//     in-flight workflows immediately and can only resume registered ones.
//  3. Call [Runtime.Start] exactly once.
//  4. Call [Runtime.Stop] to release resources. Stop is idempotent and is safe to
//     defer immediately after New, including when Start is never reached or
//     returns an error.
//
// After New returns, a Runtime's fields are immutable; its methods delegate to
// DBOS operations that are safe for concurrent use, so a Runtime is safe to
// share across goroutines.
type Runtime struct {
	dctx  dbos.Context
	drain time.Duration
}

// New constructs a Runtime and its DBOS context. It does not launch the engine:
// workflows MUST be registered against [Runtime.DBOS] before [Runtime.Start].
//
// New connects to the system database and runs migrations, so it performs I/O.
// It honors the deadline or cancellation of base, and base scopes the engine's
// lifetime. On success the caller owns the returned Runtime and MUST call
// [Runtime.Stop] to release the database connection, even if it never calls
// Start.
func New(base context.Context, cfg Config) (*Runtime, error) {
	if cfg.AppName == "" {
		return nil, fmt.Errorf("scheduler: Config.AppName is required")
	}
	if cfg.SystemDatabaseURL == "" {
		return nil, fmt.Errorf("scheduler: Config.SystemDatabaseURL is required")
	}

	drain := cfg.ShutdownTimeout
	if drain <= 0 {
		drain = DefaultShutdownTimeout
	}

	dcfg := dbos.Config{
		AppName:            cfg.AppName,
		ApplicationVersion: cfg.AppVersion,
		DatabaseURL:        cfg.SystemDatabaseURL,
		Logger:             cfg.Logger,
		// Patching lets a workflow-code change that inserts steps recover workflows
		// from an earlier deploy: a named dbos.Patch guards the new path so a run that
		// already passed the point replays its old shape while new runs take the new
		// code. It requires a set ApplicationVersion, which is always the case here.
		// See docs/ADMISSION-DEPLOY.md.
		EnablePatching: cfg.AppVersion != "",
	}
	if cfg.ConfigureDBOS != nil {
		cfg.ConfigureDBOS(&dcfg)
	}
	dctx, err := dbos.NewContext(base, dcfg)
	if err != nil {
		return nil, fmt.Errorf("scheduler: initialize DBOS context: %w", err)
	}

	return &Runtime{dctx: dctx, drain: drain}, nil
}

// DBOS returns the underlying execution context.
//
// Register workflows against it before Start:
//
//	dbos.RegisterWorkflow(rt.DBOS(), myWorkflow)
//
// and run them after Start:
//
//	handle, err := dbos.RunWorkflow(rt.DBOS(), myWorkflow, input)
func (r *Runtime) DBOS() dbos.Context { return r.dctx }

// Start launches the engine and MUST be called exactly once, after every
// workflow is registered and after every dependency those workflows close over
// is fully constructed.
//
// Start resumes, synchronously, all workflows that were in flight when a prior
// process exited. A resumed workflow can execute its next step immediately after
// Start returns, so that step MUST NOT observe a half-built dependency graph.
//
// Calling Start more than once returns an error and does not affect the running
// engine.
func (r *Runtime) Start() error {
	if err := dbos.Launch(r.dctx); err != nil {
		return fmt.Errorf("scheduler: launch: %w", err)
	}
	return nil
}

// Stop drains in-flight steps for up to the configured shutdown timeout, then
// releases the engine and its database connection.
//
// Stop is idempotent: the first call shuts down and reports any error; later
// calls are no-ops that return nil. It is safe to call even if Start was never
// called or returned an error, which makes `defer rt.Stop()` correct immediately
// after New.
//
// Order Stop correctly relative to other resources: stop accepting new work
// (for example, stop the HTTP listener) before calling Stop, and close any pool
// a final step still needs only after Stop returns. Shutdown proceeds in reverse
// order of construction.
func (r *Runtime) Stop() error {
	if err := dbos.Shutdown(r.dctx, r.drain); err != nil {
		return fmt.Errorf("scheduler: shutdown: %w", err)
	}
	return nil
}

// ConcurrencyQueue registers a queue that limits how many of its workflows run
// at once across all processes that share the system database.
//
// This global limit is enforced in the database, which is what an in-process
// semaphore cannot do: during a rolling deploy two processes run at once, and
// only a database-backed limit keeps "at most globalLimit workflows executing"
// true across both. Enqueue onto the returned queue with:
//
//	dbos.RunWorkflow(rt.DBOS(), fn, input, dbos.WithQueue(q))
//
// globalLimit MUST be >= 1. Zero is rejected rather than forwarded, because DBOS
// treats an unset global concurrency as "no limit" — the exact unbounded
// behavior a concurrency cap exists to prevent.
//
// ConcurrencyQueue sets the queue's global concurrency itself; use extra to
// configure other queue properties only (for example a rate limiter or
// priority), not global concurrency. Queues may be registered before or after
// Start.
func (r *Runtime) ConcurrencyQueue(name string, globalLimit int, extra ...dbos.QueueOption) (dbos.Queue, error) {
	if name == "" {
		return nil, fmt.Errorf("scheduler: queue name is required")
	}
	if globalLimit < 1 {
		return nil, fmt.Errorf("scheduler: queue %q global limit must be >= 1, got %d", name, globalLimit)
	}

	opts := make([]dbos.QueueOption, 0, len(extra)+1)
	opts = append(opts, dbos.WithGlobalConcurrency(globalLimit))
	opts = append(opts, extra...)

	q, err := dbos.RegisterQueue(r.dctx, name, opts...)
	if err != nil {
		return nil, fmt.Errorf("scheduler: register queue %q: %w", name, err)
	}
	return q, nil
}

// Wake delivers a message to a waiting workflow from outside any workflow — for
// example from an HTTP webhook handler or an approval endpoint. The target
// workflow receives the message with dbos.Recv[P](ctx, topic, timeout).
//
// Delivery is durable: DBOS stores the message in the system database, and it is
// delivered even if it arrives before the workflow reaches its Recv. Pass one
// non-empty idempotencyKey when the caller itself may retry; DBOS then inserts
// that logical message at most once for the destination, with the first payload
// winning if a caller incorrectly reuses the key with different content.
// Without a key, each Wake call is a distinct message. The message is persisted,
// so keep it small and free of secrets.
//
// topic MUST be derived deterministically from the task (see the package-level
// determinism contract) so that the caller and the workflow agree on it without
// coordinating. The type parameter P MUST match the type the workflow's Recv
// expects. Call Wake only after [Runtime.Start].
func Wake[P any](r *Runtime, targetWorkflowID, topic string, msg P, idempotencyKey ...string) error {
	if targetWorkflowID == "" {
		return fmt.Errorf("scheduler: Wake target workflow ID is required")
	}
	if topic == "" {
		return fmt.Errorf("scheduler: Wake topic is required")
	}
	if len(idempotencyKey) > 1 {
		return fmt.Errorf("scheduler: Wake accepts at most one idempotency key")
	}
	var opts []dbos.SendOption
	if len(idempotencyKey) == 1 {
		if idempotencyKey[0] == "" {
			return fmt.Errorf("scheduler: Wake idempotency key cannot be empty")
		}
		opts = append(opts, dbos.WithIdempotencyKey(idempotencyKey[0]))
	}
	if err := dbos.Send(r.dctx, targetWorkflowID, msg, topic, opts...); err != nil {
		return fmt.Errorf("scheduler: wake workflow %s on topic %q: %w", targetWorkflowID, topic, err)
	}
	return nil
}
