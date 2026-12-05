package operation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	defaultConcurrency    = 32
	defaultSweepInterval  = 5 * time.Second
	defaultLeaseTTL       = time.Minute
	defaultWakeBatch      = 64
	defaultPollBatch      = 32
	defaultCommandBatch   = 32
	defaultCommandRetries = 5
)

// Config paces the runner. Zero fields select the defaults.
type Config struct {
	// Concurrency caps simultaneously driven operations per worker process.
	Concurrency int
	// PerOrgCap caps one tenant's in-flight loop operations across every worker
	// (0 = uncapped). The lease claim enforces it, so a tenant with a backlog is
	// held to its share while other tenants' queued work is still claimed.
	PerOrgCap int
	// SweepInterval and LeaseTTL pace the lease sweep and heartbeat.
	SweepInterval time.Duration
	LeaseTTL      time.Duration
	// WakeBatch bounds how many parent wakes one delivery pass routes.
	WakeBatch int
	// PollBatch bounds how many due event-mode operations one poll pass reconciles;
	// CommandBatch bounds how many provider commands one pass executes.
	PollBatch    int
	CommandBatch int
	// CommandRetries is how many times a failing command is retried before it is
	// failed for good, so a permanently broken command cannot spin forever.
	CommandRetries int
}

// ChildWakeRouter folds a settled child operation into its parent operation rather
// than routing the wake to a task. The operation Service implements it: it completes
// the invocation that placed the child, delivers the outcome into the parent's live
// session, and runs the parent driver's child-settled hook. A nil router leaves
// every wake to route to its task, which is correct for a deployment that places no
// child operations.
type ChildWakeRouter interface {
	RouteChildSettled(ctx context.Context, childOperationID string) error
}

// Deps are the runner's collaborators. Drivers and EventDrivers are the two
// registries, each keyed by operation kind: loop drivers are leased and driven,
// event drivers are reconciled on a poll and execute enqueued provider commands.
// Signals routes parent wakes. Guard yields live authority; a nil guard falls
// back to each operation's claim-time snapshot. ChildRouter folds a settled child
// operation's terminal wake into its parent; nil routes every wake to its task.
type Deps struct {
	Store        *storage.Store
	Drivers      []LoopDriver
	EventDrivers []EventDriver
	Signals      *signals.TaskSignalRouter
	ChildRouter  ChildWakeRouter
	Guard        TaskGuard
	EffectGuard  *Guard
	// Admission is the platform rate and capacity controller. Nil leaves every
	// operation-internal effect admitted on authority alone, as before; set, each
	// effect a driver claims is also admitted against the platform limits.
	Admission *admission.Controller
	// Gate closes once a newer version is active: the runner keeps driving
	// what it holds and claims nothing new. Nil is always open.
	Gate   *workgate.Gate
	Clock  shadway.Clock
	Logger *slog.Logger
}

// Runner is the durable operation loop. It leases queued and stalled loop
// operations, drives each under a fenced Handle with a lease heartbeat, and
// routes settled and parked operations' wakes to their tasks. It is the browser
// runner generalized: a ticker finds work, each operation gets its own goroutine
// and heartbeat, and losing the fence cancels that goroutine at once.
type Runner struct {
	store        *storage.Store
	drivers      map[string]LoopDriver
	eventDrivers map[string]EventDriver
	signals      *signals.TaskSignalRouter
	childRouter  ChildWakeRouter
	guard        TaskGuard
	effectGuard  *Guard
	admission    *admission.Controller
	gate         *workgate.Gate
	clock        shadway.Clock
	cfg          Config
	logger       *slog.Logger

	sem    chan struct{}
	inWork sync.Map // operation id -> struct{}, the operations this process drives

	// kick wakes the command dispatch the instant a live-call delivery is enqueued,
	// so a settled invocation reaches the call without waiting for the sweep. Buffered
	// by one so a kick that races a running sweep is not lost and extra kicks coalesce.
	kick chan struct{}
	// wake runs the sweep at once, so an operation a person is waiting on
	// starts without waiting for the next tick. Buffered by one, like kick.
	wake chan struct{}
	// deliver routes parent wakes at once, so a job learns its operation
	// settled without waiting for the next tick. Buffered by one, like kick.
	deliver  chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// NewRunner assembles the runner and validates its required collaborators.
func NewRunner(d Deps, cfg Config) (*Runner, error) {
	if d.Store == nil {
		return nil, fmt.Errorf("operation: Store is required")
	}
	if d.Signals == nil {
		return nil, fmt.Errorf("operation: Signals is required")
	}
	if d.Clock == nil {
		return nil, fmt.Errorf("operation: Clock is required")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultConcurrency
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweepInterval
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if cfg.WakeBatch <= 0 {
		cfg.WakeBatch = defaultWakeBatch
	}
	if cfg.PollBatch <= 0 {
		cfg.PollBatch = defaultPollBatch
	}
	if cfg.CommandBatch <= 0 {
		cfg.CommandBatch = defaultCommandBatch
	}
	if cfg.CommandRetries <= 0 {
		cfg.CommandRetries = defaultCommandRetries
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	drivers := make(map[string]LoopDriver, len(d.Drivers))
	for _, dr := range d.Drivers {
		if dr.Mode() != ModeLoop {
			return nil, fmt.Errorf("operation: driver %q is registered as a loop driver but reports mode %d", dr.Kind(), dr.Mode())
		}
		drivers[dr.Kind()] = dr
	}
	eventDrivers := make(map[string]EventDriver, len(d.EventDrivers))
	for _, dr := range d.EventDrivers {
		if dr.Mode() != ModeEvent {
			return nil, fmt.Errorf("operation: driver %q is registered as an event driver but reports mode %d", dr.Kind(), dr.Mode())
		}
		eventDrivers[dr.Kind()] = dr
	}
	return &Runner{
		store: d.Store, drivers: drivers, eventDrivers: eventDrivers,
		signals: d.Signals, childRouter: d.ChildRouter,
		guard: d.Guard, effectGuard: d.EffectGuard, admission: d.Admission, gate: d.Gate,
		clock: d.Clock, cfg: cfg, logger: logger,
		sem:     make(chan struct{}, cfg.Concurrency),
		kick:    make(chan struct{}, 1),
		wake:    make(chan struct{}, 1),
		deliver: make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}, nil
}

// KickCommands wakes the command dispatch at once so a just-enqueued live-call
// delivery is sent without waiting for the next sweep. It never blocks: a kick that
// finds the buffer full coalesces into the pending wake.
func (r *Runner) KickCommands() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// SweepNow leases queued operations at once, so one a person just asked for
// starts without waiting for the next sweep. It never blocks.
func (r *Runner) SweepNow() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// DeliverWakesNow routes undelivered parent wakes at once, so the task an
// operation belongs to resumes without waiting for the next sweep. It never
// blocks.
func (r *Runner) DeliverWakesNow() {
	select {
	case r.deliver <- struct{}{}:
	default:
	}
}

// Start begins the sweep. Call once.
func (r *Runner) Start() {
	r.wg.Add(1)
	go r.loop()
}

// Stop signals the sweep and every in-flight operation to unwind, then waits.
// Abandoned operations keep their leases, so another process reclaims and
// reconciles them.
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
			r.deliverWakes()
			r.sweep()
			r.sweepPolls()
			r.sweepInvocationDeliveries()
			r.sweepCommands()
			r.sweepNeeds()
		case <-r.wake:
			r.sweep()
		case <-r.deliver:
			r.deliverWakes()
		case <-r.kick:
			// A delivery was just enqueued: dispatch commands now for low latency. The
			// enqueue already happened, so only the dispatch needs waking.
			r.sweepCommands()
		}
	}
}

// sweep leases as many loop operations as there are free concurrency slots and
// hands each to its own goroutine. One lease claim per slot keeps a process from
// over-committing past its concurrency cap.
func (r *Runner) sweep() {
	if !r.gate.Open() {
		return
	}
	free := cap(r.sem) - len(r.sem)
	if free <= 0 {
		return
	}
	token := "op-" + randToken()
	now := r.clock.Now().UTC()
	ops, err := r.store.LeaseOperations(context.Background(), token, now.Add(r.cfg.LeaseTTL), now, r.cfg.PerOrgCap, free)
	if err != nil {
		r.logger.Error("operation: lease sweep", "error", err)
		return
	}
	for _, op := range ops {
		if _, busy := r.inWork.LoadOrStore(op.ID, struct{}{}); busy {
			continue
		}
		r.sem <- struct{}{}
		r.wg.Add(1)
		go func(op storage.Operation, token string) {
			defer r.wg.Done()
			defer func() { <-r.sem }()
			defer r.inWork.Delete(op.ID)
			r.drive(op, token)
			// A drive ends when the operation settles or parks, which writes a
			// parent wake and frees a slot. Act on both now rather than at the
			// next tick; the database trigger does the same for other processes.
			r.DeliverWakesNow()
			r.SweepNow()
		}(op, token)
	}
}

// drive runs one leased operation under a run-scoped context tied to a lease
// heartbeat. If the fence is lost the context cancels and the goroutine unwinds
// without touching the operation its successor now owns.
func (r *Runner) drive(leased storage.Operation, token string) {
	driver, ok := r.drivers[leased.Kind]
	if !ok {
		// No driver registered for this kind. Leave the operation leased; the
		// lease expires and a process that does know the kind reclaims it.
		r.logger.Error("operation: no driver for kind", "operation", leased.ID, "kind", leased.Kind)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.wg.Add(1)
	go r.heartbeat(ctx, cancel, leased.ID, token)

	h := &Handle{store: r.store, guard: r.guard, effectGuard: r.effectGuard, admission: r.admission, clock: r.clock, token: token, op: leased}
	if err := driver.Drive(ctx, h); err != nil {
		if errors.Is(err, storage.ErrLeaseLost) || errors.Is(err, context.Canceled) {
			r.logger.Info("operation: abandoned to takeover", "operation", leased.ID)
			return
		}
		r.logger.Error("operation: drive", "operation", leased.ID, "kind", leased.Kind, "error", err)
	}
}

// sweepPolls reconciles event-mode operations whose adaptive poll is due. Each is
// leased and handed to its driver's Observe under a fenced Handle, like a loop
// drive but for a single reconciliation read: the driver settles the operation or
// reschedules its next poll before returning. A missed webhook is how an
// operation reaches here; an on-time provider leaves nothing due.
func (r *Runner) sweepPolls() {
	if len(r.eventDrivers) == 0 || !r.gate.Open() {
		return
	}
	free := cap(r.sem) - len(r.sem)
	if free <= 0 {
		return
	}
	if free > r.cfg.PollBatch {
		free = r.cfg.PollBatch
	}
	token := "op-" + randToken()
	now := r.clock.Now().UTC()
	ops, err := r.store.LeasePollableOperations(context.Background(), token, now.Add(r.cfg.LeaseTTL), now, free)
	if err != nil {
		r.logger.Error("operation: poll sweep", "error", err)
		return
	}
	for _, op := range ops {
		if _, busy := r.inWork.LoadOrStore(op.ID, struct{}{}); busy {
			continue
		}
		r.sem <- struct{}{}
		r.wg.Add(1)
		go func(op storage.Operation, token string) {
			defer r.wg.Done()
			defer func() { <-r.sem }()
			defer r.inWork.Delete(op.ID)
			r.drivePoll(op, token)
		}(op, token)
	}
}

// drivePoll runs one operation's reconciliation. Unlike a loop drive it does not
// heartbeat: a poll is a single quick provider read the driver bounds itself, and
// the lease TTL covers it. A lost fence or a driver error is logged; the lease is
// left to expire so a later pass retries.
func (r *Runner) drivePoll(leased storage.Operation, token string) {
	driver, ok := r.eventDrivers[leased.Kind]
	if !ok {
		r.logger.Error("operation: no event driver for kind", "operation", leased.ID, "kind", leased.Kind)
		return
	}
	h := &Handle{store: r.store, guard: r.guard, effectGuard: r.effectGuard, admission: r.admission, clock: r.clock, token: token, op: leased}
	if err := driver.Observe(context.Background(), h); err != nil {
		if errors.Is(err, storage.ErrLeaseLost) {
			return
		}
		r.logger.Error("operation: observe", "operation", leased.ID, "kind", leased.Kind, "error", err)
	}
}

// sweepCommands executes enqueued provider commands outside any transaction. A
// mutation only ever enqueues a command (a stop-call, an authority push); this is
// where the provider is actually called, idempotently, so a mutation retry never
// repeats a network call and a provider timeout never holds a transaction open. A
// command that keeps failing is retried until its attempt cap, then failed.
func (r *Runner) sweepCommands() {
	if len(r.eventDrivers) == 0 || !r.gate.Open() {
		return
	}
	ctx := context.Background()
	cmds, err := r.store.ClaimPendingOperationCommands(ctx, r.cfg.CommandBatch)
	if err != nil {
		r.logger.Error("operation: claim commands", "error", err)
		return
	}
	for _, cmd := range cmds {
		op, err := r.store.GetOperation(ctx, cmd.OperationID)
		if err != nil {
			r.logger.Error("operation: command owner missing", "command", cmd.ID, "error", err)
			continue
		}
		driver, ok := r.eventDrivers[op.Kind]
		if !ok {
			r.logger.Error("operation: no event driver for command", "command", cmd.ID, "kind", op.Kind)
			continue
		}
		c := Command{ID: cmd.ID, OperationID: cmd.OperationID, Kind: cmd.Kind, Payload: cmd.Payload, Attempts: cmd.Attempts}
		if err := driver.Execute(ctx, c); err != nil {
			if markErr := r.store.MarkOperationCommandFailed(ctx, cmd.ID, r.cfg.CommandRetries, err.Error()); markErr != nil {
				r.logger.Error("operation: mark command failed", "command", cmd.ID, "error", markErr)
			}
			continue
		}
		if err := r.store.MarkOperationCommandSent(ctx, cmd.ID); err != nil {
			r.logger.Error("operation: mark command sent", "command", cmd.ID, "error", err)
		}
	}
}

// sweepInvocationDeliveries is the recovery scan for a terminal invocation whose
// delivery command was never enqueued, the crash window between settling an
// invocation and enqueuing its delivery. It re-enqueues that command, idempotently
// on the deterministic id, so the settle path's enqueue and this one cannot double.
// The ingress path and the command's own claim still arbitrate the actual delivery,
// so a recovered enqueue never delivers a result the fast path already returned.
func (r *Runner) sweepInvocationDeliveries() {
	if len(r.eventDrivers) == 0 {
		return
	}
	ctx := context.Background()
	invs, err := r.store.ListTerminalUndeliveredInvocations(ctx, r.cfg.CommandBatch)
	if err != nil {
		r.logger.Error("operation: list undelivered invocations", "error", err)
		return
	}
	for _, inv := range invs {
		op, err := r.store.GetOperation(ctx, inv.OperationID)
		if err != nil {
			r.logger.Error("operation: undelivered invocation owner missing", "invocation", inv.ID, "error", err)
			continue
		}
		// Only an event-mode operation hosts a live session to deliver into. A loop
		// operation's invocation (a browser child, later) has no session and no driver
		// that would execute the command, so leave it for that plane to handle.
		if op.RunMode != storage.RunModeEvent {
			continue
		}
		payload, err := json.Marshal(DeliverInvocationPayload{InvocationID: inv.ID})
		if err != nil {
			r.logger.Error("operation: marshal recovered delivery", "invocation", inv.ID, "error", err)
			continue
		}
		if _, _, err := r.store.EnqueueOperationCommand(ctx, deliveryCommandID(inv.ID), op.ID, CmdDeliverInvocationResult, payload); err != nil {
			r.logger.Error("operation: enqueue recovered delivery", "invocation", inv.ID, "error", err)
		}
	}
}

// sweepNeeds expires needs whose hold has lapsed. A need carries its own deadline,
// independent of the operation deadline, so a human decision that never arrives
// times out without stranding the operation: the store denies the gated effect,
// releases its reservation, wakes the parent blocked, and returns the operation to
// running for its driver to react. Expiry is idempotent, so an answer that raced
// the sweep simply finds the need already resolved.
func (r *Runner) sweepNeeds() {
	ctx := context.Background()
	now := r.clock.Now().UTC()
	needs, err := r.store.ListExpiredPendingNeeds(ctx, now, r.cfg.WakeBatch)
	if err != nil {
		r.logger.Error("operation: list expired needs", "error", err)
		return
	}
	for _, n := range needs {
		if _, err := r.store.ExpireOperationNeed(ctx, n.ID, now); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			r.logger.Error("operation: expire need", "need", n.ID, "operation", n.OperationID, "error", err)
			continue
		}
		// A live invocation parked on the lapsed need is settled and its timeout spoken
		// into the call, so a person who never answered does not strand the action.
		if err := settleInvocationDeniedOnNeed(ctx, r.store, r.KickCommands, n.ID, invErrApprovalTimedOut, now, r.logger); err != nil {
			r.logger.Error("operation: settle invocation on need expiry", "need", n.ID, "error", err)
		}
	}
}

// heartbeat renews the lease at half the TTL. A renewal that reports the fence
// lost cancels the run context at once: a stalled process stops acting the moment
// its successor takes over.
func (r *Runner) heartbeat(ctx context.Context, cancel context.CancelFunc, id, token string) {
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
			if err := r.store.RenewOperationLease(ctx, id, token, until); err != nil {
				if !errors.Is(err, context.Canceled) {
					r.logger.Info("operation: lease lost, canceling", "operation", id)
				}
				cancel()
				return
			}
		}
	}
}

// deliverWakes routes every undelivered parent wake to its task and stamps it
// delivered. Delivery is idempotent on the signal id, so a crash between routing
// and stamping simply retries on the next pass.
func (r *Runner) deliverWakes() {
	ctx := context.Background()
	wakes, err := r.store.ListUndeliveredWakes(ctx, r.cfg.WakeBatch)
	if err != nil {
		r.logger.Error("operation: list undelivered wakes", "error", err)
		return
	}
	for _, w := range wakes {
		// A settled child operation folds into its parent, not the task: the parent
		// driver delivers the outcome into its live session and decides when to settle
		// itself. Only the terminal wake folds; a child's mid-run need wake still routes
		// to its task, where the ordinary need-answer path resolves it.
		if w.ParentOperationID != "" && r.childRouter != nil && WakeTerminal(w.Kind) {
			if err := r.childRouter.RouteChildSettled(ctx, w.OperationID); err != nil {
				r.logger.Error("operation: route child settle", "operation", w.OperationID, "parent", w.ParentOperationID, "error", err)
				continue // leave unstamped; retry next pass
			}
			if err := r.store.MarkOperationWakeDelivered(ctx, w.OperationID, w.Seq); err != nil {
				r.logger.Error("operation: stamp child wake", "operation", w.OperationID, "error", err)
			}
			continue
		}
		if w.TaskID == "" {
			// An operation with no task cannot wake one. Stamp it delivered so the
			// sweep stops re-reading it.
			if err := r.store.MarkOperationWakeDelivered(ctx, w.OperationID, w.Seq); err != nil {
				r.logger.Error("operation: stamp taskless wake", "operation", w.OperationID, "error", err)
			}
			continue
		}
		sig := signals.Signal{
			Source: "operation", SignalID: fmt.Sprintf("%s:%d", w.OperationID, w.Seq),
			Capability: "operation", Kind: w.Kind, TaskID: w.TaskID,
			Payload: wakePayload(w.Data), Proof: operationProof(w.OperationID),
			OccurredAt: r.clock.Now().UTC(),
		}
		if err := r.signals.Route(ctx, sig); err != nil {
			r.logger.Error("operation: route wake", "operation", w.OperationID, "error", err)
			continue // leave unstamped; retry next pass
		}
		if err := r.store.MarkOperationWakeDelivered(ctx, w.OperationID, w.Seq); err != nil {
			r.logger.Error("operation: stamp wake", "operation", w.OperationID, "error", err)
		}
	}
}

// randToken is a fresh random hex string for a lease fence. Uniqueness across
// takeovers is all the fence needs.
func randToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
