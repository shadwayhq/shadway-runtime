package admission

import (
	"log/slog"
	"sort"
	"sync"
)

// A Meter is a soft, best-effort sink for admission observability: per-plane
// verdict counts and the current state of each provider breaker. It never affects
// a decision, so losing a count costs an operator a data point, never a contract.
//
// The repo has no metrics backend yet, so this keeps the numbers in process and
// exposes them two ways: a Snapshot an operator endpoint can render, and a Log the
// background service dumps periodically. When a real backend arrives it wraps this
// same seam rather than threading a new dependency through every call site.
//
// A nil *Meter is the disabled state and every method is a no-op, so a deployment
// that wires no meter pays nothing and no call site needs an enabled check.
type Meter struct {
	mu       sync.Mutex
	verdicts map[verdictKey]uint64
	breakers map[breakerKey]bool // open?
}

// verdictKey counts one plane's outcomes separately by verdict, because "how often
// is the effect plane deferring" and "how often is the edge denying" answer
// different operational questions.
type verdictKey struct {
	plane   Plane
	verdict Verdict
}

// NewMeter builds an empty meter. Pass its result where a *Meter is wanted; pass
// nil to leave observability off.
func NewMeter() *Meter {
	return &Meter{
		verdicts: map[verdictKey]uint64{},
		breakers: map[breakerKey]bool{},
	}
}

// Verdict records one admission outcome on a plane. It is called on the decision's
// hot path, so it takes only the lock and a map bump.
func (m *Meter) Verdict(plane Plane, v Verdict) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.verdicts[verdictKey{plane: plane, verdict: v}]++
	m.mu.Unlock()
}

// Breaker records the latest open/closed state of one provider credential pool, so
// a snapshot shows which vendors are currently being shielded rather than a count
// of transitions.
func (m *Meter) Breaker(provider, account string, open bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.breakers[breakerKey{provider: provider, account: account}] = open
	m.mu.Unlock()
}

// VerdictCount is one plane's tally for one verdict, the flattened form a snapshot
// returns so callers do not depend on the internal key type.
type VerdictCount struct {
	Plane   Plane
	Verdict Verdict
	Count   uint64
}

// BreakerState is one credential pool's current breaker state in a snapshot.
type BreakerState struct {
	Provider string
	Account  string
	Open     bool
}

// Snapshot is a point-in-time copy of the meter's counters, ordered so repeated
// dumps read consistently. A nil meter yields the zero snapshot.
type Snapshot struct {
	Verdicts []VerdictCount
	Breakers []BreakerState
}

// Snapshot copies the current counters under the lock.
func (m *Meter) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	snap := Snapshot{
		Verdicts: make([]VerdictCount, 0, len(m.verdicts)),
		Breakers: make([]BreakerState, 0, len(m.breakers)),
	}
	for k, n := range m.verdicts {
		snap.Verdicts = append(snap.Verdicts, VerdictCount{Plane: k.plane, Verdict: k.verdict, Count: n})
	}
	for k, open := range m.breakers {
		snap.Breakers = append(snap.Breakers, BreakerState{Provider: k.provider, Account: k.account, Open: open})
	}
	sort.Slice(snap.Verdicts, func(i, j int) bool {
		if snap.Verdicts[i].Plane != snap.Verdicts[j].Plane {
			return snap.Verdicts[i].Plane < snap.Verdicts[j].Plane
		}
		return snap.Verdicts[i].Verdict < snap.Verdicts[j].Verdict
	})
	sort.Slice(snap.Breakers, func(i, j int) bool {
		if snap.Breakers[i].Provider != snap.Breakers[j].Provider {
			return snap.Breakers[i].Provider < snap.Breakers[j].Provider
		}
		return snap.Breakers[i].Account < snap.Breakers[j].Account
	})
	return snap
}

// Log dumps the current counters as one structured line per plane and one per open
// breaker. It skips entirely on a nil meter or an empty snapshot so a quiet
// deployment does not spam its logs. Only open breakers are logged, since a closed
// one is the uninteresting steady state.
func (m *Meter) Log(logger *slog.Logger) {
	if m == nil || logger == nil {
		return
	}
	snap := m.Snapshot()
	for _, v := range snap.Verdicts {
		logger.Info("admission verdicts",
			"plane", v.Plane.String(), "verdict", v.Verdict.String(), "count", v.Count)
	}
	for _, b := range snap.Breakers {
		if !b.Open {
			continue
		}
		logger.Warn("admission breaker open", "provider", b.Provider, "account", b.Account)
	}
}
