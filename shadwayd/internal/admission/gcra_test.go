package admission

import (
	"testing"
	"time"
)

// The GCRA state must let a full burst through at once, then meter the sustained
// rate exactly, then recover as time passes. This is the property the review
// insisted on: burst has a rigorous meaning, and a reject reserves nothing.
func TestGCRABurstThenSustainedThenRecover(t *testing.T) {
	// 10 units per second, bucket depth 5.
	g := newGCRA(CompiledRate{Rate: 10, Period: time.Second, Burst: 5})
	base := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	// Five units at the same instant all conform: that is the burst.
	tat := time.Time{}
	for i := range 5 {
		res := g.admit(1, base, tat)
		if !res.ok {
			t.Fatalf("burst unit %d rejected, want admitted", i)
		}
		tat = res.newTAT
	}

	// The sixth at the same instant must defer. The stored tat is untouched, so the
	// wait costs nothing, and the retry time is one emission interval out (100ms).
	res := g.admit(1, base, tat)
	if res.ok {
		t.Fatal("sixth unit admitted, want deferred once the burst is spent")
	}
	wantRetry := base.Add(100 * time.Millisecond)
	if !res.retryAt.Equal(wantRetry) {
		t.Errorf("retryAt = %v, want %v", res.retryAt, wantRetry)
	}

	// After one emission interval, exactly one more unit conforms.
	res = g.admit(1, wantRetry, tat)
	if !res.ok {
		t.Errorf("unit at the advertised retry time was rejected")
	}

	// After a long idle the bucket is full again: five back-to-back conform.
	tat = time.Time{}
	idle := base.Add(time.Hour)
	for i := range 5 {
		res := g.admit(1, idle, tat)
		if !res.ok {
			t.Fatalf("post-idle burst unit %d rejected", i)
		}
		tat = res.newTAT
	}
}

// A multi-unit arrival is charged as its whole cost at once, so a request for
// more than the burst cannot slip through.
func TestGCRAMultiUnitCost(t *testing.T) {
	g := newGCRA(CompiledRate{Rate: 10, Period: time.Second, Burst: 5})
	base := time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)

	if res := g.admit(5, base, time.Time{}); !res.ok {
		t.Fatal("a cost-5 arrival into a depth-5 bucket should conform")
	}
	if res := g.admit(6, base, time.Time{}); res.ok {
		t.Fatal("a cost-6 arrival into a depth-5 bucket must defer")
	}
}
