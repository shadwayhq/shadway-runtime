package app

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

const (
	mandateStartInterval = 15 * time.Second
	mandateStartBatch    = 256
	mandateStartTimeout  = 30 * time.Second
)

type createdMandateStore interface {
	ListCreatedMandateTaskIDs(context.Context, int32) ([]string, error)
}

// mandateStarter closes the only non-transactional seam in mandate creation:
// the application commit and DBOS workflow submission live in different systems.
// It continuously re-submits committed created mandates under their stable task
// id, which DBOS treats idempotently.
type mandateStarter struct {
	store   createdMandateStore
	starter service.Starter
	log     *slog.Logger
	// gate stops a superseded runtime submitting runs: DBOS stamps a run with
	// the submitter's version, and only that version's workers dequeue it, so
	// a run submitted here would run on replaced code or not at all.
	gate *workgate.Gate

	stopOnce sync.Once
	started  atomic.Bool
	stop     chan struct{}
	done     chan struct{}
	// kick runs a reconcile now rather than at the next tick. An API-only
	// process creates runs this worker must start, and signals it here. Buffered
	// by one so kicks during a pass coalesce into one more pass.
	kick chan struct{}
}

func newMandateStarter(store createdMandateStore, starter service.Starter, gate *workgate.Gate, logger *slog.Logger) *mandateStarter {
	return &mandateStarter{
		store: store, starter: starter, log: logger, gate: gate,
		stop: make(chan struct{}), done: make(chan struct{}), kick: make(chan struct{}, 1),
	}
}

// Kick asks for a reconcile pass now. It never blocks.
func (r *mandateStarter) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *mandateStarter) Start() {
	if !r.started.CompareAndSwap(false, true) {
		return
	}
	go r.loop()
}

func (r *mandateStarter) Stop() {
	if !r.started.Load() {
		return
	}
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

func (r *mandateStarter) loop() {
	defer close(r.done)
	ticker := time.NewTicker(mandateStartInterval)
	defer ticker.Stop()
	for {
		r.reconcile()
		select {
		case <-r.stop:
			return
		case <-ticker.C:
		case <-r.kick:
		}
	}
}

func (r *mandateStarter) reconcile() {
	if !r.gate.Open() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), mandateStartTimeout)
	defer cancel()
	ids, err := r.store.ListCreatedMandateTaskIDs(ctx, mandateStartBatch)
	if err != nil {
		r.log.Warn("app: list mandates awaiting workflow start", "error", err)
		return
	}
	for _, taskID := range ids {
		if err := r.starter.Start(ctx, taskID); err != nil {
			r.log.Warn("app: reconcile mandate workflow start", "task_id", taskID, "error", err)
		}
	}
}
