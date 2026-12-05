package admission

import "time"

// gcra is the pure rate decision: the generic cell rate algorithm, a token
// bucket with a rigorous notion of burst. It holds no state of its own. The
// caller loads the one narrow row for a (rule, scope), passes the stored
// theoretical arrival time in, and on an allow stores the returned tat back under
// the same row lock. Keeping the arithmetic here, out of SQL, makes burst mean
// exactly one thing and keeps it unit-testable against an injected clock.
//
// The state is a single instant, the theoretical arrival time (tat): the moment
// the bucket would next be exactly empty. A zero tat is an empty bucket, because
// the zero time is far in the past, so a never-seen scope starts with full burst
// available and needs no seeding row.
type gcra struct {
	// emissionNs is the sustained cost of one unit: period / rate, in nanoseconds.
	emissionNs int64
	// toleranceNs is the burst allowance: how far ahead of now the tat may sit and
	// still admit, i.e. burst * emissionNs. It is what lets a bucket absorb a burst
	// before the sustained rate binds.
	toleranceNs int64
}

// newGCRA builds the algorithm for a compiled rate rule. It must not be called
// with rate <= 0: a rate of zero is "allow none", a hard cap the policy layer
// turns into a Deny, never an eternal wait here. Burst is floored at one so a
// single unit can always eventually pass.
func newGCRA(rate CompiledRate) gcra {
	burst := max(rate.Burst, 1)
	// Divide last to keep the interval as precise as integer nanoseconds allow.
	emissionNs := rate.Period.Nanoseconds() / rate.Rate
	return gcra{
		emissionNs:  emissionNs,
		toleranceNs: burst * emissionNs,
	}
}

// gcraResult is the outcome of one admission against the rate state.
type gcraResult struct {
	// ok is true when the arrival conforms and may proceed. On ok, newTAT is the
	// value to store back; retryAt is zero.
	ok     bool
	newTAT time.Time
	// retryAt, set only when ok is false, is when the same arrival would conform.
	// The stored tat is unchanged on a reject, so a deferred arrival costs nothing.
	retryAt time.Time
}

// admit decides whether cost units may arrive at now given the stored tat. On a
// conforming arrival it advances the tat by the units' emission cost; on a
// non-conforming one it leaves the tat untouched and reports when to retry, so a
// Defer reserves no tokens.
func (g gcra) admit(cost int64, now, tat time.Time) gcraResult {
	if cost < 1 {
		cost = 1
	}
	// The bucket cannot drain below empty: an arrival after a long idle starts from
	// now, not from a stale tat in the past.
	start := tat
	if start.Before(now) {
		start = now
	}
	newTAT := start.Add(time.Duration(cost*g.emissionNs) * time.Nanosecond)

	// allowAt is the earliest instant this arrival conforms: the new tat pulled
	// back by the burst tolerance. While allowAt is in the future the burst is
	// spent and the arrival must wait for it.
	allowAt := newTAT.Add(-time.Duration(g.toleranceNs) * time.Nanosecond)
	if allowAt.After(now) {
		return gcraResult{ok: false, retryAt: allowAt}
	}
	return gcraResult{ok: true, newTAT: newTAT}
}
