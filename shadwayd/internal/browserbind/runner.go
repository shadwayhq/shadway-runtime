package browserbind

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// TaskGuard answers whether a task's mandate still authorizes work, and yields
// the current effective authority to project into the reasoner's prompt. The
// app implements it over the re-verified signed mandate; the runner consults it
// before every computer-effect step so a canceled or expired mandate stops the
// run mid-flight — the browser child never outlives the authority that started
// it.
type TaskGuard interface {
	Check(ctx context.Context, taskID string) (TaskAuthority, error)
}

// TaskAuthority is the live authority projection for one task.
type TaskAuthority struct {
	// Runnable is false when the mandate is canceled, paused, or expired — the
	// run must stop.
	Runnable bool
	// Revoked distinguishes a hard stop (canceled/expired) from a soft one, so
	// the run settles with the right error code.
	Revoked bool
	// Version identifies the authority the step acted under, recorded on the
	// step for audit.
	Version int
	// MandateID and Principal scope and attribute protected disclosure
	// authorizations. They come from the freshly verified mandate.
	MandateID string
	Principal string
	// Prohibitions and MaxSpendMinor are the live constraints, refreshed each
	// step so an amendment binds from the next action.
	Prohibitions  []string
	MaxSpendMinor int64
}

// ProtectedDisclosure is the browser runner's narrow execution port onto the
// protected plane. Authorization returns references; only Materialize yields a
// short-lived value, immediately at the provider sink.
type ProtectedDisclosure interface {
	ResolveAlias(ctx context.Context, taskID, alias string) (runtimeadapt.ResolvedAlias, bool, error)
	Authorize(ctx context.Context, intent protecteddata.DisclosureIntent, actorID string) (runtimeadapt.DisclosureDecision, error)
	Materialize(ctx context.Context, authorizationID string) (protecteddata.Plaintext, error)
	MarkDelivered(ctx context.Context, authorizationID string) error
	MarkUnknown(ctx context.Context, authorizationID string) error
}

type eventRecorder interface {
	Record(ctx context.Context, taskID string, ev agent.Event) error
}

// ProxyAuthorizer mints a per-run egress credential for a restricted run and
// returns the proxy URL plus its revocation. Nil disables enforcement (the
// domain list stays advisory).
type ProxyAuthorizer interface {
	Authorize(runID string, domains []string) (proxyURL string, revoke func(), err error)
}

// Runner is the durable browser loop: it leases queued and stalled runs, drives
// observe→reason→claim→act→settle against the provider's Sessions surface, and
// wakes the owning task when a run settles. It is the phonebind.Sweeper's shape
// for long work: a ticker finds runs, each run gets its own goroutine with a
// lease heartbeat, and losing the fence cancels that goroutine at once.
type Runner struct {
	gate       *workgate.Gate
	store      *storage.Store
	sessions   browser.Sessions
	reason     *reasoner
	signals    *signals.TaskSignalRouter
	guard      TaskGuard
	proxy      ProxyAuthorizer
	disclosure ProtectedDisclosure
	leak       protecteddata.Guard
	recorder   eventRecorder
	clock      shadway.Clock
	cfg        Config
	logger     *slog.Logger

	sem    chan struct{}
	inWork sync.Map // operationID -> struct{}, the runs this process is driving

	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// RunnerDeps are the runner's collaborators, built later than the channel half
// because the model registry, signal router, and task guard are assembled
// downstream in the composition sequence.
type RunnerDeps struct {
	Sessions   browser.Sessions
	Reasoner   *reasoner
	Signals    *signals.TaskSignalRouter
	Guard      TaskGuard
	Proxy      ProxyAuthorizer
	Disclosure ProtectedDisclosure
	// Leak is the protected-data leak guard the driver uses to prove a
	// sensitive run's DOM text is free of value-shaped content before any
	// observation resumes. Nil fails closed: a sensitive run's observations
	// stay withheld.
	Leak protecteddata.Guard
	// Gate closes once a newer version is active; nil is always open.
	Gate   *workgate.Gate
	Logger *slog.Logger
}

// NewRunner assembles the runner from the binding and its downstream deps.
func (b *Binding) NewRunner(d RunnerDeps) *Runner {
	concurrency := b.cfg.Concurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		store: b.store, sessions: d.Sessions, reason: d.Reasoner,
		signals: d.Signals, guard: d.Guard, proxy: d.Proxy,
		disclosure: d.Disclosure, leak: d.Leak, gate: d.Gate,
		recorder: storage.NewRecorder(b.store, b.clock),
		clock:    b.clock, cfg: b.cfg, logger: logger,
		sem:  make(chan struct{}, concurrency),
		stop: make(chan struct{}),
	}
}

// Start begins the lease sweep. Call once.
func (r *Runner) Start() {
	r.wg.Add(1)
	go r.loop()
}

// Stop signals the sweep and every in-flight run to unwind, then waits. The
// runs it abandons keep their leases, so another process (or this one on
// restart) reclaims and reconciles them.
func (r *Runner) Stop(ctx context.Context) error {
	r.stopOnce.Do(func() { close(r.stop) })
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) loop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.sweep()
		}
	}
}

// sweep leases as many runs as there are free concurrency slots and hands each
// to its own goroutine. A lease claim per slot keeps a single process from
// over-committing beyond its concurrency cap.
func (r *Runner) sweep() {
	if !r.gate.Open() {
		return
	}
	free := cap(r.sem) - len(r.sem)
	if free <= 0 {
		return
	}
	token := "browser-" + randToken()
	now := r.clock.Now().UTC()
	runs, err := r.store.LeaseBrowserRuns(context.Background(), token, now.Add(r.cfg.LeaseTTL), now, r.cfg.PerOrgCap, free)
	if err != nil {
		r.logger.Error("browserbind: lease sweep", "error", err)
		return
	}
	for _, run := range runs {
		if _, busy := r.inWork.LoadOrStore(run.OperationID, struct{}{}); busy {
			continue
		}
		r.sem <- struct{}{}
		r.wg.Add(1)
		go func(run storage.BrowserRun, token string) {
			defer r.wg.Done()
			defer func() { <-r.sem }()
			defer r.inWork.Delete(run.OperationID)
			r.drive(run, token)
		}(run, token)
	}
}

// drive runs the leased run's state machine under a run-scoped context tied to
// a lease heartbeat: if the fence is ever lost, the context cancels and the
// goroutine unwinds without touching the run the successor now owns.
func (r *Runner) drive(leased storage.BrowserRun, token string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The sweep goroutine that called drive already holds this run's wg slot;
	// only the heartbeat needs one more.
	r.wg.Add(1)
	go r.heartbeat(ctx, cancel, leased.OperationID, token)

	d := &driver{
		r: r, ctx: ctx, token: token, op: leased.OperationID,
		runID: leased.ID, taskID: leased.TaskID,
	}
	if err := d.run(); err != nil {
		if errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, context.Canceled) {
			r.logger.Info("browserbind: abandoned run to takeover", "run", leased.ID)
			return
		}
		r.logger.Error("browserbind: drive run", "run", leased.ID, "error", err)
	}
}

// heartbeat renews the lease at half the TTL. A renewal that reports the fence
// lost cancels the run context immediately — that is the whole point of the
// fence: a stalled process stops acting the moment its successor takes over.
func (r *Runner) heartbeat(ctx context.Context, cancel context.CancelFunc, op, token string) {
	defer r.wg.Done()
	ticker := time.NewTicker(r.cfg.LeaseTTL / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			cancel()
			return
		case <-ticker.C:
			until := r.clock.Now().UTC().Add(r.cfg.LeaseTTL)
			if err := r.store.RenewBrowserRunLease(ctx, op, token, until); err != nil {
				if !errors.Is(err, context.Canceled) {
					r.logger.Info("browserbind: lease lost, canceling run", "op", op)
				}
				cancel()
				return
			}
		}
	}
}

// randToken is a lease/session-nonce source: a fresh random hex string. The
// fence needs uniqueness across takeovers; randomness gives it for free.
func randToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
