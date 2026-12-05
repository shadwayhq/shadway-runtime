package operation

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	defaultInvocationSweepInterval = 5 * time.Second
	defaultInvocationLeaseTTL      = 30 * time.Second
	defaultInvocationConcurrency   = 8
	defaultInvocationBatch         = 16
)

// InvocationRunnerConfig paces the invocation runner. Zero fields select defaults.
type InvocationRunnerConfig struct {
	// Concurrency caps invocations one worker process runs at once. This is the
	// invocation plane's own budget, independent of the operation runner's, so a
	// burst of in-call actions never starves the durable operation loop.
	Concurrency int
	// SweepInterval paces the recovery sweep. The low-latency path is the in-process
	// kick after a claim; the sweep only backstops a missed kick and reclaims leases.
	SweepInterval time.Duration
	// LeaseTTL bounds how long a claimed invocation may run before another worker may
	// reclaim it, and paces the heartbeat that renews it.
	LeaseTTL time.Duration
	// Batch bounds how many invocations one sweep leases.
	Batch int
}

// invocationSettler runs one leased invocation through the action pipeline and
// records its outcome. *InvocationService is the production implementation; the
// interface lets the runner's leasing, concurrency, and broadcast be tested
// against a fake settler without the full compile-and-authorize pipeline.
type invocationSettler interface {
	Settle(ctx context.Context, inv storage.OperationInvocation) (storage.OperationInvocation, error)
}

// InvocationRunner is the leased, durable worker for live in-call actions. It is a
// sibling of the operation Runner with its own concurrency budget: it leases
// queued and lease-expired invocations, drives each under a fenced lease with a
// heartbeat, and settles it through the InvocationService. It never touches the
// operation loop's semaphore, so the three planes (operation, invocation, live
// command) run independently.
//
// Latency comes from the in-process kick, not the sweep: the HTTP ingress that
// claims an invocation calls Kick, waking the sweep at once, and waits on Await
// for the completion broadcast up to its own short budget. The periodic sweep is
// recovery only, for a kick lost to a crash and for reclaiming a stalled lease.
type InvocationRunner struct {
	store   *storage.Store
	settler invocationSettler
	gate    *workgate.Gate
	clock   shadway.Clock
	cfg     InvocationRunnerConfig
	logger  *slog.Logger

	sem    chan struct{}
	inWork sync.Map // invocation id -> struct{}, the invocations this process drives

	mu      sync.Mutex
	waiters map[string][]chan struct{} // invocation id -> completion waiters

	kick     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// InvocationRunnerDeps are the runner's collaborators. All are required.
type InvocationRunnerDeps struct {
	Store   *storage.Store
	Service *InvocationService
	// Gate closes once a newer version is active; nil is always open.
	Gate   *workgate.Gate
	Clock  shadway.Clock
	Logger *slog.Logger
}

// NewInvocationRunner assembles the runner and validates its collaborators.
func NewInvocationRunner(d InvocationRunnerDeps, cfg InvocationRunnerConfig) (*InvocationRunner, error) {
	if d.Store == nil || d.Service == nil || d.Clock == nil {
		return nil, errors.New("operation: Store, Service, and Clock are required")
	}
	r, err := newInvocationRunner(d.Store, d.Service, d.Clock, d.Logger, cfg)
	if err != nil {
		return nil, err
	}
	r.gate = d.Gate
	return r, nil
}

// newInvocationRunner is the shared constructor. It takes the settler as an
// interface so a test can drive the runner's leasing, concurrency, and broadcast
// against a fake, without the compile-and-authorize pipeline.
func newInvocationRunner(store *storage.Store, settler invocationSettler, clock shadway.Clock, logger *slog.Logger, cfg InvocationRunnerConfig) (*InvocationRunner, error) {
	if store == nil || settler == nil || clock == nil {
		return nil, errors.New("operation: Store, Service, and Clock are required")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultInvocationConcurrency
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultInvocationSweepInterval
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultInvocationLeaseTTL
	}
	if cfg.Batch <= 0 {
		cfg.Batch = defaultInvocationBatch
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &InvocationRunner{
		store: store, settler: settler, clock: clock, cfg: cfg, logger: logger,
		sem:     make(chan struct{}, cfg.Concurrency),
		waiters: make(map[string][]chan struct{}),
		// The kick is buffered by one so a claim that races the sweep is never lost:
		// a kick delivered while a sweep runs leaves the buffer full and the next
		// select picks it up, and extra kicks collapse into the one pending wake.
		kick: make(chan struct{}, 1),
		stop: make(chan struct{}),
	}, nil
}

// Start begins the sweep. Call once.
func (r *InvocationRunner) Start() {
	r.wg.Add(1)
	go r.loop()
}

// Stop signals the sweep and every in-flight invocation to unwind, then waits. A
// leased invocation abandoned mid-flight keeps its lease, so another process
// reclaims it.
func (r *InvocationRunner) Stop(ctx context.Context) error {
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

// Kick wakes the sweep immediately so a just-claimed invocation runs without
// waiting for the next tick. It never blocks: a kick that finds the buffer full
// coalesces into the pending wake.
func (r *InvocationRunner) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Await returns a channel closed when the invocation reaches a terminal state,
// and a deregister function the caller must call (defer) to release the waiter.
// The HTTP ingress selects on this channel against its own short deadline, then
// re-reads the authoritative row: a wake is only a hint to look, never the result
// itself. An invocation already terminal at registration closes the channel at
// once, so a settle that raced the caller is not missed.
func (r *InvocationRunner) Await(ctx context.Context, id string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	r.mu.Lock()
	r.waiters[id] = append(r.waiters[id], ch)
	r.mu.Unlock()

	deregister := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		w := r.waiters[id]
		for i := range w {
			if w[i] == ch {
				r.waiters[id] = append(w[:i], w[i+1:]...)
				break
			}
		}
		if len(r.waiters[id]) == 0 {
			delete(r.waiters, id)
		}
	}

	// Close the race window: the invocation may have settled between the claim and
	// this registration, so its broadcast would have found no waiter. A read that
	// sees it already terminal wakes this caller at once.
	if inv, err := r.store.GetOperationInvocation(ctx, id); err == nil && storage.InvocationTerminal(inv.Status) {
		r.notify(id)
	}
	return ch, deregister
}

// notify closes and clears every waiter for an invocation. Closing is the wake;
// the waiter re-reads the row for the authoritative outcome.
func (r *InvocationRunner) notify(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.waiters[id] {
		close(ch)
	}
	delete(r.waiters, id)
}

func (r *InvocationRunner) loop() {
	defer r.wg.Done()
	ticker := time.NewTicker(r.cfg.SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.sweep()
		case <-r.kick:
			r.sweep()
		}
	}
}

// sweep leases as many runnable invocations as there are free concurrency slots
// and hands each to its own goroutine. One lease claim per free slot keeps a
// process from over-committing past its budget.
func (r *InvocationRunner) sweep() {
	if !r.gate.Open() {
		return
	}
	free := cap(r.sem) - len(r.sem)
	if free <= 0 {
		return
	}
	if free > r.cfg.Batch {
		free = r.cfg.Batch
	}
	token := "inv-" + randToken()
	now := r.clock.Now().UTC()
	invs, err := r.store.LeaseOperationInvocations(context.Background(), token, now.Add(r.cfg.LeaseTTL), now, free)
	if err != nil {
		r.logger.Error("operation: lease invocations", "error", err)
		return
	}
	for _, inv := range invs {
		if _, busy := r.inWork.LoadOrStore(inv.ID, struct{}{}); busy {
			continue
		}
		r.sem <- struct{}{}
		r.wg.Add(1)
		go func(inv storage.OperationInvocation) {
			defer r.wg.Done()
			defer func() { <-r.sem }()
			defer r.inWork.Delete(inv.ID)
			r.drive(inv)
		}(inv)
	}
}

// drive settles one leased invocation under a run-scoped context tied to a lease
// heartbeat. A lost fence cancels the context so the goroutine stops acting on an
// invocation its successor now owns. It broadcasts completion once the invocation
// reaches a terminal state so a waiting ingress wakes.
func (r *InvocationRunner) drive(inv storage.OperationInvocation) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.wg.Add(1)
	go r.heartbeat(ctx, cancel, inv.ID, inv.LeaseToken)

	settled, err := r.settler.Settle(ctx, inv)
	if err != nil {
		if errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, context.Canceled) {
			// A takeover owns this invocation now; drop it silently.
			return
		}
		// An infrastructure error left the invocation leased. Let the lease expire so
		// a later sweep retries under a fresh owner rather than settling on a bad read.
		r.logger.Error("operation: settle invocation", "invocation", inv.ID, "error", err)
		return
	}
	if storage.InvocationTerminal(settled.Status) {
		r.notify(settled.ID)
	}
}

// heartbeat renews the lease at half the TTL. A renewal that reports the fence
// lost cancels the run context at once, so a stalled process stops acting the
// moment its successor takes over.
func (r *InvocationRunner) heartbeat(ctx context.Context, cancel context.CancelFunc, id, token string) {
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
			if err := r.store.RenewOperationInvocationLease(ctx, id, token, until); err != nil {
				if !errors.Is(err, context.Canceled) {
					r.logger.Info("operation: invocation lease lost, canceling", "invocation", id)
				}
				cancel()
				return
			}
		}
	}
}
