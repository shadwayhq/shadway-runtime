// Package workgate tells a runtime whether it may take new work.
//
// A Cloud Run deploy shifts traffic to the new revision but leaves the old
// revision's instance up while connections it holds drain, which can take many
// minutes. Its background loops kept leasing operations and starting jobs all
// that time, so new work ran on code the deploy had replaced. The deploy now
// names the version it rolled out (storage.SetActiveAppVersion), and a runtime
// running any other version finishes what it holds and claims nothing new.
//
// Only claiming is gated. Lease renewals, drives already under way, parked
// workflows waking in-process, and idempotent delivery keep running, so work
// in hand is never cut off mid-step.
package workgate

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// pollInterval is how often the active version is read: about as long as a
// loop's own sweep, so a superseded runtime stops claiming within a pass or two.
const pollInterval = 5 * time.Second

// Reader reads the active application version; storage.Store is one.
type Reader interface {
	GetActiveAppVersion(ctx context.Context) (string, error)
}

// Gate reports whether this runtime may take new work. A nil *Gate is open
// and its Start and Stop do nothing, so a loop built without one behaves as
// before.
type Gate struct {
	read    Reader
	version string
	log     *slog.Logger

	open     atomic.Bool
	started  atomic.Bool
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

// New builds a gate for a runtime running version. It is open until its first
// read says otherwise.
func New(read Reader, version string, logger *slog.Logger) *Gate {
	g := &Gate{read: read, version: version, log: logger, stop: make(chan struct{}), done: make(chan struct{})}
	g.open.Store(true)
	return g
}

// Open reports whether this runtime may claim new work now.
func (g *Gate) Open() bool {
	return g == nil || g.open.Load()
}

// Start reads the active version once, so a runtime booted after a newer
// deploy never claims, then keeps it current until Stop.
func (g *Gate) Start(ctx context.Context) {
	if g == nil || !g.started.CompareAndSwap(false, true) {
		return
	}
	g.refresh(ctx)
	go g.loop()
}

// Stop ends the poll and waits for it. Safe to call without Start.
func (g *Gate) Stop() {
	if g == nil {
		return
	}
	g.stopOnce.Do(func() { close(g.stop) })
	if g.started.Load() {
		<-g.done
	}
}

func (g *Gate) loop() {
	defer close(g.done)
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), pollInterval)
			g.refresh(ctx)
			cancel()
		}
	}
}

// refresh reads the active version and opens or closes the gate. A failed read
// keeps the last answer: the database being away stops the loops anyway, and
// flapping would be worse than either answer.
func (g *Gate) refresh(ctx context.Context) {
	active, err := g.read.GetActiveAppVersion(ctx)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		g.set(true, "")
	case err != nil:
		g.log.Warn("workgate: read the active version", "error", err)
	default:
		g.set(active == g.version, active)
	}
}

func (g *Gate) set(open bool, active string) {
	if g.open.Swap(open) == open {
		return
	}
	if open {
		g.log.Info("workgate: this version is active again; taking new work", "version", g.version)
		return
	}
	g.log.Info("workgate: another version is active; finishing held work and taking no new work",
		"version", g.version, "active", active)
}
