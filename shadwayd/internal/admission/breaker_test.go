package admission

import (
	"testing"
	"time"
)

// testClock is a hand-advanced clock so breaker tests never sleep.
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestBreaker(cfg BreakerConfig, clk *testClock) *BreakerRegistry {
	// jitter fixed at zero keeps cooldowns exact; a dedicated jitter test overrides it.
	return NewBreakerRegistry(cfg, clk.now, func() float64 { return 0 })
}

var breakerCfg = BreakerConfig{FailureThreshold: 3, BaseCooldown: time.Second, MaxCooldown: time.Minute}

// A disabled breaker (zero threshold) admits everything and its record methods do
// nothing, so a deployment that has not opted in behaves as if the breaker is absent.
func TestBreakerDisabledIsNoOp(t *testing.T) {
	r := NewBreakerRegistry(BreakerConfig{}, nil, nil)
	if r != nil {
		t.Fatal("a zero threshold should disable the breaker (nil registry)")
	}
	// The nil-safe methods must not panic and must always admit.
	r.RecordFailure("anthropic", "", 0)
	if admit, _ := r.Allow("anthropic", ""); !admit {
		t.Fatal("a disabled breaker refused a call")
	}
}

// Failures below the threshold keep the breaker closed, and one clean call clears
// the run so only consecutive failures trip it.
func TestBreakerClosedUntilThreshold(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	r.RecordFailure("anthropic", "", 0)
	r.RecordFailure("anthropic", "", 0)
	if admit, _ := r.Allow("anthropic", ""); !admit {
		t.Fatal("breaker opened before reaching the threshold")
	}
	r.RecordSuccess("anthropic", "") // resets the run
	r.RecordFailure("anthropic", "", 0)
	r.RecordFailure("anthropic", "", 0)
	if admit, _ := r.Allow("anthropic", ""); !admit {
		t.Fatal("a success did not clear the failure run")
	}
}

// The threshold opens the breaker; it refuses until the cooldown elapses, then
// admits exactly one half-open probe and holds the rest off.
func TestBreakerOpensAndProbes(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	for range 3 {
		r.RecordFailure("anthropic", "", 0)
	}
	admit, retryAt := r.Allow("anthropic", "")
	if admit {
		t.Fatal("breaker admitted while open")
	}
	if want := clk.now().Add(time.Second); !retryAt.Equal(want) {
		t.Fatalf("retryAt = %v, want %v", retryAt, want)
	}

	clk.advance(time.Second) // cooldown elapses
	if admit, _ := r.Allow("anthropic", ""); !admit {
		t.Fatal("breaker did not admit a half-open probe after the cooldown")
	}
	if admit, _ := r.Allow("anthropic", ""); admit {
		t.Fatal("breaker admitted a second call while a probe was in flight")
	}
}

// A successful half-open probe closes the breaker and clears the backoff.
func TestBreakerProbeSuccessCloses(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	for range 3 {
		r.RecordFailure("anthropic", "", 0)
	}
	clk.advance(time.Second)
	r.Allow("anthropic", "") // take the probe
	r.RecordSuccess("anthropic", "")

	if admit, _ := r.Allow("anthropic", ""); !admit {
		t.Fatal("breaker stayed shut after a successful probe")
	}
}

// A failed half-open probe re-opens the breaker with a doubled cooldown, so a
// vendor that stays sick is probed less and less often up to the cap.
func TestBreakerProbeFailureBacksOff(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	for range 3 {
		r.RecordFailure("anthropic", "", 0)
	}
	clk.advance(time.Second)
	r.Allow("anthropic", "")            // probe
	r.RecordFailure("anthropic", "", 0) // probe failed: second open

	_, retryAt := r.Allow("anthropic", "")
	if want := clk.now().Add(2 * time.Second); !retryAt.Equal(want) {
		t.Fatalf("second-open cooldown = %v, want a doubled %v", retryAt.Sub(clk.now()), 2*time.Second)
	}
}

// A vendor Retry-After longer than the computed backoff extends the cooldown, so a
// vendor asking for a long pause is honored.
func TestBreakerHonorsRetryAfter(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	r.RecordFailure("anthropic", "", 0)
	r.RecordFailure("anthropic", "", 0)
	r.RecordFailure("anthropic", "", 30*time.Second) // trips, with a long hint

	_, retryAt := r.Allow("anthropic", "")
	if want := clk.now().Add(30 * time.Second); !retryAt.Equal(want) {
		t.Fatalf("retryAt = %v, want the honored Retry-After %v", retryAt, want)
	}
}

// Distinct (provider, account) keys are independent: one credential pool's outage
// never opens another's breaker.
func TestBreakerKeysAreIndependent(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	r := newTestBreaker(breakerCfg, clk)

	for range 3 {
		r.RecordFailure("anthropic", "managed", 0)
	}
	if admit, _ := r.Allow("anthropic", "managed"); admit {
		t.Fatal("the tripped pool still admits")
	}
	if admit, _ := r.Allow("anthropic", "byok_acme"); !admit {
		t.Fatal("a sibling credential pool was opened by another's failures")
	}
	if admit, _ := r.Allow("openai", "managed"); !admit {
		t.Fatal("a sibling vendor was opened by another's failures")
	}
}

// Jitter lengthens the cooldown by the configured fraction, so many instances do
// not all re-probe at the same instant.
func TestBreakerJitterExtendsCooldown(t *testing.T) {
	clk := &testClock{t: time.Unix(0, 0)}
	cfg := breakerCfg
	cfg.Jitter = 0.5
	r := NewBreakerRegistry(cfg, clk.now, func() float64 { return 1 }) // max jitter draw

	for range 3 {
		r.RecordFailure("anthropic", "", 0)
	}
	_, retryAt := r.Allow("anthropic", "")
	// base 1s + 0.5 * 1.0 * 1s = 1.5s
	if want := clk.now().Add(1500 * time.Millisecond); !retryAt.Equal(want) {
		t.Fatalf("jittered cooldown = %v, want %v", retryAt.Sub(clk.now()), 1500*time.Millisecond)
	}
}
