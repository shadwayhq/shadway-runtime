package ingresshttp

import (
	"sync"
	"time"
)

// providerLimiter is a per-provider in-process token bucket in front of translator
// dispatch. It shields Shadway from one vendor's redelivery storm without ever
// touching a tenant's limits: the key is the provider, never an org. It is SOFT,
// like the tenant edge, and per instance. The provider set is small and fixed, so
// a plain map under a mutex is enough.
type providerLimiter struct {
	now          func() time.Time
	capacity     float64
	refillPerSec float64
	maxKeys      int

	mu      sync.Mutex
	buckets map[string]*providerBucket
}

type providerBucket struct {
	tokens float64
	last   time.Time
}

// newProviderLimiter builds a limiter admitting rps arrivals per second with a
// one-second burst. A non-positive rps disables limiting.
func newProviderLimiter(rps int, now func() time.Time, limits ...int) *providerLimiter {
	if rps <= 0 {
		return nil
	}
	maxKeys := 0
	if len(limits) > 0 {
		maxKeys = limits[0]
	}
	return &providerLimiter{
		now: now, capacity: float64(rps), refillPerSec: float64(rps),
		maxKeys: maxKeys, buckets: make(map[string]*providerBucket),
	}
}

// allow charges one token to a provider. A nil limiter admits everything, so the
// caller does not branch on whether limiting is configured.
func (l *providerLimiter) allow(provider string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	t := l.now()
	if _, exists := l.buckets[provider]; !exists && l.maxKeys > 0 && len(l.buckets) >= l.maxKeys-1 {
		// Keep one bounded shared bucket for every unseen identity after the key
		// budget is full. This caps memory without letting key rotation bypass rate
		// limiting; overflow peers contend for the same finite tokens.
		provider = "\x00overflow"
	}
	b := l.buckets[provider]
	if b == nil {
		b = &providerBucket{tokens: l.capacity, last: t}
		l.buckets[provider] = b
	}
	b.tokens = min(l.capacity, b.tokens+t.Sub(b.last).Seconds()*l.refillPerSec)
	b.last = t
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}
