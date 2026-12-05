package admission

import (
	"math/rand"
	"sync"
	"time"
)

// CodeProviderRateLimited is the code a provider bulkhead or an open breaker
// surfaces. It is distinct from a tenant rate limit so an operator can tell "we
// are shielding a struggling vendor" apart from "this tenant is over its own
// rate", even though both defer.
const CodeProviderRateLimited = "provider_rate_limited"

// A circuit breaker is SOFT, per-instance protection, not an authoritative
// decision. Its only job is to stop a healthy instance from hammering a vendor
// that is already refusing, and to spread recovery so a herd of parked callers
// does not retry in lockstep. It holds no durable state and never touches
// Postgres: a wrong call here costs a few extra vendor errors or a slightly late
// recovery, never a contract violation. The authoritative provider limit is the
// capacity semaphore in the effect transaction; this sits in front of it.

// BreakerConfig tunes the breaker. A zero FailureThreshold disables the breaker
// entirely: NewBreakerRegistry then returns nil, and the nil-safe methods make
// every call a no-op, so a deployment that has not opted in pays nothing.
type BreakerConfig struct {
	// FailureThreshold is the run of consecutive trip-worthy failures that opens a
	// closed breaker. One clean call resets the run.
	FailureThreshold int

	// BaseCooldown is how long the first open lasts. Each consecutive open without a
	// successful probe in between doubles it, up to MaxCooldown.
	BaseCooldown time.Duration

	// MaxCooldown caps the exponential backoff so a persistently sick vendor is
	// re-probed at a bounded floor rather than never.
	MaxCooldown time.Duration

	// Jitter is the fraction of a cooldown, in [0,1), added at random when a breaker
	// opens. It desynchronizes the recovery of many instances and many parked
	// callers so they do not all probe the vendor at the same instant.
	Jitter float64
}

// breakerState is the position in the classic three-state cycle.
type breakerState int

const (
	// stateClosed passes calls and counts consecutive failures.
	stateClosed breakerState = iota + 1
	// stateOpen refuses calls until the cooldown elapses.
	stateOpen
	// stateHalfOpen lets a single probe through to test whether the vendor recovered.
	stateHalfOpen
)

// breaker is the state for one (provider, account) key.
type breaker struct {
	state breakerState

	// failures is the current run of consecutive trip-worthy failures while closed.
	failures int

	// opens is how many times this breaker has opened without a clean probe since it
	// last fully closed, the exponent for the backoff.
	opens int

	// openUntil is when an open breaker becomes eligible for a half-open probe.
	openUntil time.Time

	// probing is set while a half-open probe is outstanding, so the breaker admits
	// exactly one test call and holds the rest off until that call reports back.
	probing bool
}

// breakerKey is one credential pool at one vendor. A Shadway-managed account and a
// tenant's BYOK account are distinct keys, so one tenant's outage never opens the
// breaker on another's credentials.
type breakerKey struct {
	provider string
	account  string
}

// BreakerRegistry holds the per-instance breakers, one per (provider, account). It
// is safe for concurrent use. A nil registry is the disabled state, and all of its
// methods are no-ops, so callers need no enabled check.
type BreakerRegistry struct {
	cfg    BreakerConfig
	now    func() time.Time
	jitter func() float64 // returns [0,1); injected so tests are deterministic

	mu       sync.Mutex
	breakers map[breakerKey]*breaker
}

// NewBreakerRegistry builds a registry from cfg. A FailureThreshold of zero or less
// disables the breaker: this returns nil, whose nil-safe methods do nothing, which
// is the dormant default until a deployment tunes real thresholds. now and jitter
// are injected for tests; nil now uses the wall clock and nil jitter uses math/rand.
func NewBreakerRegistry(cfg BreakerConfig, now func() time.Time, jitter func() float64) *BreakerRegistry {
	if cfg.FailureThreshold <= 0 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	if jitter == nil {
		jitter = rand.Float64
	}
	return &BreakerRegistry{
		cfg:      cfg,
		now:      now,
		jitter:   jitter,
		breakers: map[breakerKey]*breaker{},
	}
}

// Allow reports whether a call to (provider, account) may proceed now. When it
// refuses, retryAt is when the caller should re-attempt, which the provider plane
// turns into a Defer under CodeProviderRateLimited. A closed breaker always admits;
// an open one refuses until its cooldown elapses, then admits a single probe.
func (r *BreakerRegistry) Allow(provider, account string) (admit bool, retryAt time.Time) {
	if r == nil {
		return true, time.Time{}
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.at(provider, account)

	switch b.state {
	case stateOpen:
		if now.Before(b.openUntil) {
			return false, b.openUntil
		}
		// The cooldown elapsed. Move to half-open and let this one call be the probe.
		b.state = stateHalfOpen
		b.probing = true
		return true, time.Time{}
	case stateHalfOpen:
		if b.probing {
			// A probe is already in flight. Hold everyone else off with a coarse retry
			// hint until it reports back and the breaker either closes or re-opens.
			return false, now.Add(r.cfg.BaseCooldown)
		}
		b.probing = true
		return true, time.Time{}
	default:
		return true, time.Time{}
	}
}

// RecordSuccess reports a clean call. It fully resets the breaker: a successful
// half-open probe closes it, and a success while closed clears a partial failure
// run, so only consecutive failures trip it.
func (r *BreakerRegistry) RecordSuccess(provider, account string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.at(provider, account)
	b.state = stateClosed
	b.failures = 0
	b.opens = 0
	b.probing = false
	b.openUntil = time.Time{}
}

// RecordFailure reports a trip-worthy failure: a vendor rate limit or a 5xx-class
// outage, never a caller's own bad request. retryAfter is the vendor's Retry-After
// hint when it gave one, honored when it exceeds the computed backoff. A failed
// half-open probe re-opens immediately with a longer cooldown; a run of failures
// while closed opens once the threshold is reached.
func (r *BreakerRegistry) RecordFailure(provider, account string, retryAfter time.Duration) {
	if r == nil {
		return
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.at(provider, account)

	switch b.state {
	case stateHalfOpen:
		// The probe confirmed the vendor is still unhealthy.
		r.open(b, now, retryAfter)
	case stateClosed:
		b.failures++
		if b.failures >= r.cfg.FailureThreshold {
			r.open(b, now, retryAfter)
		}
	default:
		// Already open: a late failure from a call that slipped through before the open
		// carries no new information, so it does not extend the cooldown.
	}
}

// open moves a breaker to open with an exponentially backed-off, jittered cooldown.
func (r *BreakerRegistry) open(b *breaker, now time.Time, retryAfter time.Duration) {
	b.opens++
	cooldown := backoff(r.cfg.BaseCooldown, r.cfg.MaxCooldown, b.opens)
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	cooldown += time.Duration(r.cfg.Jitter * r.jitter() * float64(cooldown))

	b.state = stateOpen
	b.openUntil = now.Add(cooldown)
	b.failures = 0
	b.probing = false
}

// at returns the breaker for a key, creating a closed one on first use. The caller
// holds the lock.
func (r *BreakerRegistry) at(provider, account string) *breaker {
	k := breakerKey{provider: provider, account: account}
	b := r.breakers[k]
	if b == nil {
		b = &breaker{state: stateClosed}
		r.breakers[k] = b
	}
	return b
}

// backoff is base doubled once per open, capped at ceiling. opens counts from one
// (the first open returns base). A non-positive base disables the wait.
func backoff(base, ceiling time.Duration, opens int) time.Duration {
	if base <= 0 {
		return 0
	}
	d := base
	for i := 1; i < opens; i++ {
		d *= 2
		if ceiling > 0 && d >= ceiling {
			return ceiling
		}
	}
	if ceiling > 0 {
		d = min(d, ceiling)
	}
	return d
}
