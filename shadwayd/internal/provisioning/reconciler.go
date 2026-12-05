package provisioning

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// Reconciler pacing. The stale threshold is how long an in-flight row keeps its
// lease before it counts as abandoned; it must comfortably exceed any healthy
// provider call so the reconciler never races a live driver.
const (
	defaultInterval = 30 * time.Second
	defaultStale    = 2 * time.Minute
	claimBatch      = 20
	// driveTimeout bounds one re-driven provider operation, so a hung provider
	// cannot stall the whole reconcile pass past the next tick.
	driveTimeout = time.Minute
)

// Reconciler re-drives managed resources stranded in an in-flight status —
// a provision or release whose driver crashed between the provider call and the
// settlement. Every drive is idempotent, so finishing someone else's work is
// always safe.
type Reconciler struct {
	gate     *workgate.Gate
	svc      *Service
	interval time.Duration
	stale    time.Duration
	log      *slog.Logger

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// ReconcilerConfig overrides the production pacing; zero values keep defaults.
// Tests shrink both so a claim happens within a test's patience.
type ReconcilerConfig struct {
	Interval time.Duration
	Stale    time.Duration
}

// NewReconciler builds a reconciler over the service. Call Start to begin and
// Stop to drain; the loop goroutine does not exist until Start.
func NewReconciler(svc *Service, cfg ReconcilerConfig) *Reconciler {
	r := &Reconciler{
		svc: svc, interval: cfg.Interval, stale: cfg.Stale, log: svc.log,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
	if r.interval <= 0 {
		r.interval = defaultInterval
	}
	if r.stale <= 0 {
		r.stale = defaultStale
	}
	return r
}

// Start launches the reconcile loop.
func (r *Reconciler) Start() {
	go r.run()
}

// Stop signals the loop and waits for it to exit. Safe to call more than once.
func (r *Reconciler) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

func (r *Reconciler) run() {
	defer close(r.done)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.reconcile()
		}
	}
}

// reconcile claims one batch of abandoned in-flight rows and re-drives each.
// Errors are logged, never fatal: a resource that fails again is either settled
// as failed (provision) or stays claimable (release) for the next pass.
func (r *Reconciler) reconcile() {
	if !r.gate.Open() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), driveTimeout)
	defer cancel()
	rows, err := r.svc.store.ClaimStalledManagedResources(ctx, r.svc.clock.Now().Add(-r.stale), claimBatch)
	if err != nil {
		r.log.Error("provisioning: claim stalled resources", "err", err)
		return
	}
	for _, row := range rows {
		select {
		case <-r.stop:
			return
		default:
		}
		if _, err := r.svc.redrive(ctx, row); err != nil {
			r.log.Warn("provisioning: redrive", "resource", row.ID, "status", row.Status, "err", err)
		} else {
			r.log.Info("provisioning: recovered stranded resource", "resource", row.ID, "from", row.Status)
		}
	}
}

// UseGate stops the reconciler claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (r *Reconciler) UseGate(g *workgate.Gate) { r.gate = g }
