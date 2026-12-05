package worker

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/scheduler"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// metricsDumpInterval is how often the wake service dumps the admission meter to
// the log. There is no metrics backend yet, so a periodic structured dump is how an
// operator sees per-plane verdicts and open breakers. Zero disables the dump.
const metricsDumpInterval = time.Minute

// reapInterval is how often the durable backstop sweeps: it reclaims capacity from
// leases whose holder died without releasing, and resumes operations whose wait
// timed out in case their early-wake signal was lost. Both are safety nets over
// mechanisms that mostly self-heal (a live holder heartbeats its lease; a parked
// operation carries its own retry_at timeout), so the sweep is coarse, not tuned.
const reapInterval = 30 * time.Second

// reapBatch bounds one sweep so a large backlog is drained across several passes
// rather than in one long-held query.
const reapBatch = 256

// reapTimeout bounds one sweep pass so a slow database cannot wedge the loop.
const reapTimeout = 20 * time.Second

// wakeService is the durable-side background loop for admission's fast signals. It
// holds a dedicated LISTEN connection and, when a capacity pool frees, wakes the
// exact operations parked on it before their retry_at timeout would; when a policy
// revision advances, it invalidates the affected cache entry. Both are pure
// latency optimizations over the durable authority: a parked operation always
// carries its own retry_at timeout, so a missed signal only delays a wake. The loop
// also dumps the observability meter periodically.
type wakeService struct {
	rt    *scheduler.Runtime
	store *storage.Store
	meter *admission.Meter

	// invalidate drops one org and mode's cached policy on a policy-change signal.
	// It is nil in v1: every wired policy provider is the static platform default,
	// which caches nothing, so there is nothing to invalidate until the
	// database-backed resolver is wired. See docs/ADMISSION-DEPLOY.md.
	invalidate func(orgID, mode string)

	log *slog.Logger

	stop chan struct{}
	done chan struct{}
}

// newWakeService builds the loop. It does not start it; call Start after the DBOS
// runtime is launched, since waking a workflow requires a started runtime.
func newWakeService(rt *scheduler.Runtime, store *storage.Store, meter *admission.Meter, invalidate func(string, string), log *slog.Logger) *wakeService {
	return &wakeService{
		rt: rt, store: store, meter: meter, invalidate: invalidate, log: log,
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// Start launches the loop in the background.
func (s *wakeService) Start() { go s.run() }

// Stop signals the loop and waits for it to exit, closing the listener connection.
func (s *wakeService) Stop() {
	close(s.stop)
	<-s.done
}

func (s *wakeService) run() {
	defer close(s.done)

	// The listener's own context outlives one dial and is cancelled by Close. The
	// initial dial can fail (a database blip at boot); early-wake is optional, so
	// log and run meter dumps only rather than failing the worker.
	listener, err := s.store.Listen(context.Background(), s.log,
		storage.ChannelCapacityChanged, storage.ChannelPolicyChanged)
	if err != nil {
		s.log.Warn("admission wake: listener unavailable, early-wake off", "err", err)
	}
	var notes <-chan storage.Notification
	if listener != nil {
		notes = listener.Notifications()
		defer listener.Close()
	}

	var dump <-chan time.Time
	if metricsDumpInterval > 0 {
		t := time.NewTicker(metricsDumpInterval)
		defer t.Stop()
		dump = t.C
	}

	reapTick := time.NewTicker(reapInterval)
	defer reapTick.Stop()

	for {
		select {
		case <-s.stop:
			return
		case n, ok := <-notes:
			if !ok {
				// The listener stopped and will not resume; keep dumping the meter.
				notes = nil
				continue
			}
			s.handle(n)
		case <-dump:
			s.meter.Log(s.log)
		case <-reapTick.C:
			s.reap()
		}
	}
}

// reap is the durable backstop pass. It reclaims capacity from expired leases
// (a holder that died mid-effect without releasing) and resumes operations whose
// wait timed out without an early-wake. Releasing a lease decrements its pool
// under the row lock and fires the capacity NOTIFY, so a freed slot wakes the
// operations parked on that pool through the same path a normal release does.
func (s *wakeService) reap() {
	ctx, cancel := context.WithTimeout(context.Background(), reapTimeout)
	defer cancel()
	now := time.Now().UTC()

	// Drain expired leases in bounded batches. A short batch means the backlog is
	// clear; anything else means there is more to reclaim on the next pass.
	for {
		n, err := s.store.ReapExpiredLeases(ctx, now, reapBatch)
		if err != nil {
			s.log.Warn("admission reap: expired leases", "err", err)
			break
		}
		if n < reapBatch {
			break
		}
	}

	// Resume operations whose retry_at passed without a signal. Waking one that
	// also times out on its own dbos.Recv is harmless: the loop re-admits, which is
	// idempotent, and an operation still under pressure simply re-parks.
	due, err := s.store.DueWaits(ctx, now, reapBatch)
	if err != nil {
		s.log.Warn("admission reap: due waits", "err", err)
		return
	}
	for _, w := range due {
		s.wake(w)
	}
}

// handle routes one notification to its effect.
func (s *wakeService) handle(n storage.Notification) {
	switch n.Channel {
	case storage.ChannelCapacityChanged:
		s.wakeScope(n.Payload)
	case storage.ChannelPolicyChanged:
		s.invalidatePolicy(n.Payload)
	}
}

// wakeScope wakes every operation parked on the freed (rule, scope). The payload is
// the trigger's "rule_id|scope_kind|scope_id".
func (s *wakeService) wakeScope(payload string) {
	rule, kind, id, ok := splitScope(payload)
	if !ok {
		return
	}
	scope := admission.Scope{Kind: admission.ParseScopeKind(kind), ID: id}
	waiters, err := s.store.WaitersForScope(context.Background(), rule, scope)
	if err != nil {
		s.log.Warn("admission wake: waiters lookup", "scope", scope.String(), "err", err)
		return
	}
	for _, w := range waiters {
		s.wake(w)
	}
}

// wake signals one parked operation. The Send carries no idempotency key on
// purpose: a second signal for an already-woken operation is harmless (the loop
// re-admits, which is idempotent and cheap), whereas a fixed key would suppress a
// legitimate later wake after the operation re-parks under continued pressure.
func (s *wakeService) wake(w admission.Waiter) {
	// Operation-internal effects park on the operation driver's own topic rather
	// than the agent effect topic, so early-waking them is a separate follow-up;
	// their retry_at timeout resumes them meanwhile.
	if strings.HasPrefix(w.OperationID, "opeff:") {
		return
	}
	topic := agent.EffectAdmitTopic(w.OperationID)
	if err := scheduler.Wake(s.rt, w.WorkflowID, topic, agent.Signal{}); err != nil {
		s.log.Warn("admission early wake", "workflow", w.WorkflowID, "operation", w.OperationID, "err", err)
	}
}

// invalidatePolicy drops the cached policy for the org and mode in the payload
// ("org_id|mode"). A nil invalidator (v1) makes this a no-op.
func (s *wakeService) invalidatePolicy(payload string) {
	if s.invalidate == nil {
		return
	}
	org, mode, ok := strings.Cut(payload, "|")
	if !ok {
		return
	}
	s.invalidate(org, mode)
}

// splitScope parses a "rule|kind|id" capacity payload. The id may be empty (a
// global scope), so only the two separators are required.
func splitScope(payload string) (rule, kind, id string, ok bool) {
	rule, rest, ok := strings.Cut(payload, "|")
	if !ok {
		return "", "", "", false
	}
	kind, id, ok = strings.Cut(rest, "|")
	if !ok {
		return "", "", "", false
	}
	return rule, kind, id, true
}
