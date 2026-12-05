package ingressinbox

import (
	"sync"
	"time"
)

// maxLimiterOrgs bounds the per-org bucket map. Buckets that have refilled to
// full carry no state worth keeping, so they are the ones dropped.
const maxLimiterOrgs = 10_000

// orgLimiter is a token bucket per organization. It is per worker process and
// approximate by design: it spreads one tenant's burst over time so other
// tenants' events are routed in between, it does not enforce a contract.
type orgLimiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newOrgLimiter(rate, burst float64, now func() time.Time) *orgLimiter {
	return &orgLimiter{rate: rate, burst: burst, now: now, buckets: make(map[string]*bucket)}
}

// reserve takes one token for org. When none is left it reports false and how
// long until one will be. An empty org (an event that wakes no tenant) is
// never limited.
func (l *orgLimiter) reserve(org string) (time.Duration, bool) {
	if org == "" {
		return 0, true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[org]
	if !ok {
		if len(l.buckets) >= maxLimiterOrgs {
			l.evictFullLocked(now)
		}
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[org] = b
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.rate)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return 0, true
	}
	return time.Duration((1 - b.tokens) / l.rate * float64(time.Second)), false
}

// evictFullLocked drops buckets that would be full by now.
func (l *orgLimiter) evictFullLocked(now time.Time) {
	for org, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.rate >= l.burst {
			delete(l.buckets, org)
		}
	}
}
