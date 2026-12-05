// Package storage is shadwayd's persistence layer over one Postgres database.
// It is the single place generated sqlc rows are mapped to the service's and the
// runtime's domain types; nothing outside this package imports the generated
// code or pgx. The repositories implement the narrow runtime ports the service
// backs (ledger.Appender, agent.Recorder, and the state half of agent.Store)
// and the service's own tables.
package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Compile-time proof the store satisfies the runtime ports it exists to back.
// If a port's shape drifts, this fails to build here rather than at wiring time.
var _ ledger.Appender = (*Store)(nil)

// Store is the pgx pool plus the repository methods over it. Construct it with
// New and close it once at shutdown.
type Store struct {
	pool  *pgxpool.Pool
	q     *sqlcgen.Queries
	guard protecteddata.Guard
	// needEvents renders an operation need into the public event payload. It is
	// installed at boot by the composition root, so storage can emit need lifecycle
	// events to the outbox without depending on the API view layer. Nil means no
	// need events are emitted (a deployment or test with no event stream).
	needEvents NeedEventProjector
	// appTools lists the app tools a task may use: an app's own operations,
	// generated from connectors storage does not know. It is installed at
	// boot like needEvents; nil means tasks get none.
	appTools ToolProvider
	// dsn is kept so the LISTEN/NOTIFY listener can open its own dedicated
	// connection, independent of the pool: a LISTEN registration lives on the
	// connection and must not return to the pool, and a listener that reconnects
	// must not shrink the pool one connection per reconnect. See Listen.
	dsn string
}

// NeedEventProjector renders an operation need into the contract-shaped event
// payload ({need: ...}). mode is the owning operation's tenancy mode, which the
// need row does not carry but the view's livemode flag needs. The composition root
// installs it with UseNeedEventProjector so storage emits need events without
// importing the API view layer.
type NeedEventProjector func(need OperationNeed, mode string) (json.RawMessage, error)

// New opens a pooled connection to dsn and returns a ready Store. The store's
// leak guard defaults to a no-op; the composition root installs the real one with
// UseGuard once at boot, so tests and any deployment without the protected plane
// carry no scanning cost.
func New(ctx context.Context, dsn string) (*Store, error) {
	return NewWithPool(ctx, dsn, PoolOptions{})
}

// NewSized is New with the pool capped at maxConns connections.
func NewSized(ctx context.Context, dsn string, maxConns int32) (*Store, error) {
	return NewWithPool(ctx, dsn, PoolOptions{MaxConns: maxConns})
}

// PoolOptions sizes the app pool. A zero field keeps pgx's default, which for
// MaxConns scales with the host's CPU count rather than with what the database
// can hold, so the long-running server always sets it.
type PoolOptions struct {
	MaxConns        int32
	MinConns        int32
	MaxConnIdleTime time.Duration
	MaxConnLifetime time.Duration
}

// NewWithPool is New with explicit pool sizing.
func NewWithPool(ctx context.Context, dsn string, opts PoolOptions) (*Store, error) {
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("storage: parse %s: %w", redactDSN(dsn), err)
	}
	if opts.MaxConns > 0 {
		pc.MaxConns = opts.MaxConns
	}
	if opts.MinConns > 0 {
		pc.MinConns = min(opts.MinConns, pc.MaxConns)
	}
	if opts.MaxConnIdleTime > 0 {
		pc.MaxConnIdleTime = opts.MaxConnIdleTime
	}
	if opts.MaxConnLifetime > 0 {
		pc.MaxConnLifetime = opts.MaxConnLifetime
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("storage: open pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("storage: ping %s: %w", redactDSN(dsn), err)
	}
	return &Store{pool: pool, q: sqlcgen.New(pool), guard: protecteddata.NopGuard(), dsn: dsn}, nil
}

// UseGuard installs the leak boundary the durable sinks scan against. Call it
// exactly once, at boot, before serving begins; it is not safe to swap the guard
// while writes are in flight.
func (s *Store) UseGuard(g protecteddata.Guard) {
	if g != nil {
		s.guard = g
	}
}

// UseNeedEventProjector installs the projector that renders need lifecycle events.
// Call it once at boot, before serving begins; without it, no need events are
// emitted.
func (s *Store) UseNeedEventProjector(p NeedEventProjector) {
	if p != nil {
		s.needEvents = p
	}
}

// checkDurable scans every non-empty payload bound for one durable surface and
// returns the first guard error, so a caller aborts the write and persists
// nothing. surface names the sink for diagnostics.
func (s *Store) checkDurable(ctx context.Context, surface string, payloads ...[]byte) error {
	for _, p := range payloads {
		if len(p) == 0 {
			continue
		}
		if err := s.guard.CheckDurable(ctx, surface, p); err != nil {
			return err
		}
	}
	return nil
}

// Ping verifies that the application database is reachable. It is intentionally
// a narrow readiness probe: DBOS performs its own startup check before the HTTP
// listener is exposed, while every public request depends on this pool.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("storage: ping: %w", err)
	}
	return nil
}

// Close releases the pool. Call once, at shutdown.
func (s *Store) Close() { s.pool.Close() }

// withTx runs fn inside a single transaction — the one transaction boundary the
// repositories use. It commits on success and rolls back on any error or panic
// (the deferred Rollback is a no-op once Commit has succeeded).
func (s *Store) withTx(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: commit tx: %w", err)
	}
	return nil
}

// redactDSN strips the password from a connection string so it is safe to put in
// an error or a log line.
func redactDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "postgres://<redacted>"
	}
	if u.User != nil {
		u.User = url.UserPassword(u.User.Username(), "xxxxx")
	}
	return u.Redacted()
}

// strPtr maps an empty string to SQL NULL and any other value to itself, so an
// absent optional stores as NULL rather than an empty string masquerading as a
// value.
func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt32(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}
