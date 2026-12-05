package sse

import "testing"

// The per-key cap refuses the flooding key while a sibling key in the same org
// still connects, and releasing a stream frees its slot.
func TestConnLimiterPerKeyIsolatesAndReleases(t *testing.T) {
	l := newConnLimiter(connLimits{PerKey: 1, PerOrg: 10, Total: 10})

	rel1, ok := l.acquire("org_acme", "key_1")
	if !ok {
		t.Fatal("first stream on key_1 refused")
	}
	if _, ok := l.acquire("org_acme", "key_1"); ok {
		t.Fatal("second stream on key_1 admitted past the per-key cap")
	}
	// A different key in the same org is unaffected.
	if _, ok := l.acquire("org_acme", "key_2"); !ok {
		t.Fatal("a sibling key was refused; the per-key cap leaked across keys")
	}
	// Releasing key_1's stream frees its slot.
	rel1()
	if _, ok := l.acquire("org_acme", "key_1"); !ok {
		t.Fatal("key_1 still capped after its stream released")
	}
}

// The per-org cap bounds an org across all its keys, and release is idempotent so
// a double call cannot drive the counters negative.
func TestConnLimiterPerOrgAndIdempotentRelease(t *testing.T) {
	l := newConnLimiter(connLimits{PerOrg: 2})

	rel, ok := l.acquire("org_acme", "key_1")
	if !ok {
		t.Fatal("first acquire refused")
	}
	if _, ok := l.acquire("org_acme", "key_2"); !ok {
		t.Fatal("second acquire refused under a per-org cap of 2")
	}
	if _, ok := l.acquire("org_acme", "key_3"); ok {
		t.Fatal("third acquire admitted past the per-org cap")
	}
	rel()
	rel() // second call must be a no-op
	// Exactly one slot came back, so exactly one more admits and no more.
	if _, ok := l.acquire("org_acme", "key_3"); !ok {
		t.Fatal("no slot freed after release")
	}
	if _, ok := l.acquire("org_acme", "key_4"); ok {
		t.Fatal("an idempotent double release freed an extra slot")
	}
}

// A zero on a dimension means unlimited there.
func TestConnLimiterZeroIsUnlimited(t *testing.T) {
	l := newConnLimiter(connLimits{})
	for i := 0; i < 1000; i++ {
		if _, ok := l.acquire("org_acme", "key_1"); !ok {
			t.Fatalf("acquire %d refused under an unlimited limiter", i)
		}
	}
}
