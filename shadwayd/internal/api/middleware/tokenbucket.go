package middleware

import (
	"sync"
	"time"
)

// softLimiter is an in-process token bucket per key. It is SOFT protection: it
// lives in one instance's memory, so behind several instances it admits more
// than its nominal rate, and it is reset by a restart. That is deliberate. The
// edge uses it only to shed obvious floods cheaply, before auth and before any
// database work; the authoritative limits live in Postgres. Nothing contractual
// depends on it.
//
// Memory is bounded without a background goroutine: when the map is full a new
// key evicts idle (refilled) buckets, which are indistinguishable from never
// having existed. The clock is injected so tests advance time instead of sleeping.
type softLimiter struct {
	now func() time.Time

	capacity     float64 // burst, in tokens
	refillPerSec float64 // sustained rate
	maxKeys      int

	mu      sync.Mutex
	buckets map[string]*softBucket
}

type softBucket struct {
	tokens float64
	last   time.Time
}

// newSoftLimiter builds a limiter admitting burst tokens at once and refilling at
// refillPerSec. maxKeys bounds memory.
func newSoftLimiter(burst, refillPerSec float64, maxKeys int, now func() time.Time) *softLimiter {
	return &softLimiter{
		now: now, capacity: burst, refillPerSec: refillPerSec, maxKeys: maxKeys,
		buckets: make(map[string]*softBucket, maxKeys),
	}
}

// allow charges one token to key. It returns whether the arrival was admitted
// and, when it was not, how long until a token is available so the caller can set
// Retry-After.
func (l *softLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	t := l.now()
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= l.maxKeys {
			l.evictIdle(t)
		}
		b = &softBucket{tokens: l.capacity, last: t}
		l.buckets[key] = b
	}

	// Refill for the elapsed time, capped at the burst depth.
	b.tokens = min(l.capacity, b.tokens+t.Sub(b.last).Seconds()*l.refillPerSec)
	b.last = t

	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	// Time to accumulate the missing fraction of one token.
	wait := time.Duration((1 - b.tokens) / l.refillPerSec * float64(time.Second))
	return false, wait
}

// evictIdle drops buckets that have refilled to full, which behave identically to
// absent ones. If none are idle it removes a few arbitrary entries, since under a
// genuine flood every bucket is active and memory must still be bounded. Called
// under the lock.
func (l *softLimiter) evictIdle(t time.Time) {
	freed := false
	for k, b := range l.buckets {
		if min(l.capacity, b.tokens+t.Sub(b.last).Seconds()*l.refillPerSec) >= l.capacity {
			delete(l.buckets, k)
			freed = true
		}
	}
	if freed {
		return
	}
	// Under a genuine flood no bucket is idle, but memory must stay bounded, so
	// drop a bounded arbitrary batch. Dropping an active key only forgives it its
	// accumulated debt, which is acceptable for soft protection.
	const forceDrop = 64
	dropped := 0
	for k := range l.buckets {
		if dropped >= forceDrop {
			break
		}
		delete(l.buckets, k)
		dropped++
	}
}
