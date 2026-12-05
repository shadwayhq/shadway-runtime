package phonebind

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// defaultSweepInterval is how often the sweep advances draining numbers and ages
// out quarantines when no override is given.
const defaultSweepInterval = 60 * time.Second

// sweepTimeout bounds one sweep pass so a stuck vendor call cannot wedge the loop.
const sweepTimeout = 30 * time.Second

// Sweeper runs the converger's level-triggered Sweep on an interval — the durable
// half of convergence that finishes in-flight assignment work, unbinds drained
// numbers once their task pins clear, and returns cooled-down numbers to the
// pool, regardless of whether the low-latency post-write ConvergeAgent ran.
//
// It follows the repo's background-goroutine discipline: the loop does not exist
// until Start, and Stop signals it and waits for exit.
type Sweeper struct {
	gate      *workgate.Gate
	converger *Converger
	interval  time.Duration
	log       *slog.Logger

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// NewSweeper builds a sweeper over a converger. A zero interval keeps the default.
func NewSweeper(converger *Converger, interval time.Duration, log *slog.Logger) *Sweeper {
	if interval <= 0 {
		interval = defaultSweepInterval
	}
	return &Sweeper{
		converger: converger, interval: interval, log: log,
		stop: make(chan struct{}), done: make(chan struct{}),
	}
}

// Start launches the sweep loop.
func (s *Sweeper) Start() { go s.run() }

// Stop signals the loop and waits for it to exit. Safe to call more than once.
func (s *Sweeper) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

func (s *Sweeper) run() {
	defer close(s.done)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			if !s.gate.Open() {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), sweepTimeout)
			if err := s.converger.Sweep(ctx); err != nil {
				s.log.Warn("phonebind: sweep", "err", err)
			}
			cancel()
		}
	}
}

// UseGate stops the sweeper claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (s *Sweeper) UseGate(g *workgate.Gate) { s.gate = g }
