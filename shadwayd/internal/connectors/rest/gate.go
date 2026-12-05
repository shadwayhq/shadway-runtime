package rest

import (
	"context"
	"sync"
	"time"
)

// Gate paces one connection: a token bucket bounds the request rate and a
// semaphore bounds how many requests are in flight at once.
type Gate struct {
	slots chan struct{}

	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

// NewGate returns a gate allowing rate requests per second with the given
// burst and at most concurrency requests in flight. Non-positive values are
// clamped to one.
func NewGate(rate float64, burst, concurrency int) *Gate {
	if rate <= 0 {
		rate = 1
	}
	if burst <= 0 {
		burst = 1
	}
	if concurrency <= 0 {
		concurrency = 1
	}
	return &Gate{
		slots: make(chan struct{}, concurrency),
		rate:  rate, burst: float64(burst), tokens: float64(burst), now: time.Now,
	}
}

// Acquire waits for a token and a slot. The returned release frees the slot.
func (g *Gate) Acquire(ctx context.Context) (func(), error) {
	for {
		wait := g.take()
		if wait == 0 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-g.slots }) }, nil
}

// take removes a token, or reports how long until one is available.
func (g *Gate) take() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !g.last.IsZero() {
		g.tokens = min(g.burst, g.tokens+now.Sub(g.last).Seconds()*g.rate)
	}
	g.last = now
	if g.tokens >= 1 {
		g.tokens--
		return 0
	}
	return time.Duration((1 - g.tokens) / g.rate * float64(time.Second))
}

// Gates hands out one gate per connection, so every node, poll and metadata
// read on a connection shares its pacing within this process.
type Gates struct {
	mu    sync.Mutex
	gates map[string]*Gate
}

// NewGates returns an empty gate set.
func NewGates() *Gates { return &Gates{gates: make(map[string]*Gate)} }

// For returns the gate for a connection, creating it with the given limits.
func (g *Gates) For(connectionID string, rate float64, burst, concurrency int) *Gate {
	g.mu.Lock()
	defer g.mu.Unlock()
	gate, ok := g.gates[connectionID]
	if !ok {
		gate = NewGate(rate, burst, concurrency)
		g.gates[connectionID] = gate
	}
	return gate
}

// Forget drops a deleted connection's gate.
func (g *Gates) Forget(connectionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.gates, connectionID)
}
