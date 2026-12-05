// Package billingsync runs the background billing work: exporting metered
// usage to Metronome, refreshing each account's cached provider state, and
// stopping live operations for organizations whose balance is exhausted.
//
// Every worker is safe to run on several replicas at once; database leases
// keep them on disjoint rows.
package billingsync

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// loop runs pass every interval until stopped. A pass that reports more
// work is followed immediately by another, so a backlog drains at full speed
// while an idle worker costs one query per interval.
type loop struct {
	name     string
	interval time.Duration
	timeout  time.Duration
	pass     func(context.Context) (bool, error)
	log      *slog.Logger
	// gate stops a superseded runtime claiming billing work; nil is open.
	gate *workgate.Gate

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool
}

func (l *loop) Start() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.done != nil || l.stopped {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel, l.done = cancel, make(chan struct{})
	go l.run(ctx)
}

// Stop cancels the current pass and waits for the goroutine to exit.
func (l *loop) Stop() {
	l.mu.Lock()
	l.stopped = true
	cancel, done := l.cancel, l.done
	l.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (l *loop) run(ctx context.Context) {
	defer close(l.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		more, err := l.once(ctx)
		if err != nil && ctx.Err() == nil {
			l.log.Warn("billing worker pass failed", "worker", l.name, "error", err)
		}
		next := l.interval
		if more && err == nil {
			next = 0
		}
		timer.Reset(next)
	}
}

func (l *loop) once(parent context.Context) (bool, error) {
	if !l.gate.Open() {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(parent, l.timeout)
	defer cancel()
	return l.pass(ctx)
}

// UseGate stops these loops claiming work once a newer version is active.
func (e *Exporter) UseGate(g *workgate.Gate) { e.loop.gate = g }

// UseGate stops these loops claiming work once a newer version is active.
func (s *Syncer) UseGate(g *workgate.Gate) { s.loop.gate = g }

// UseGate stops these loops claiming work once a newer version is active.
func (s *StopSweep) UseGate(g *workgate.Gate) { s.loop.gate = g }

// UseGate stops these loops claiming work once a newer version is active.
// A superseded runtime must not resume jobs: their runs would start on
// replaced code.
func (s *ResumeSweep) UseGate(g *workgate.Gate) { s.loop.gate = g }

// UseGate stops these loops claiming work once a newer version is active.
func (r *Rentals) UseGate(g *workgate.Gate) { r.loop.gate = g }
