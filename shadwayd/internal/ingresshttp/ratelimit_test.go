package ingresshttp

import (
	"testing"
	"time"
)

// The provider bucket admits a one-second burst, refuses the overflow, refills as
// the clock advances, and keeps providers independent so one vendor's storm never
// throttles another.
func TestProviderLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newProviderLimiter(2, func() time.Time { return now })

	if !l.allow("retell") || !l.allow("retell") {
		t.Fatal("the initial burst of 2 was not admitted")
	}
	if l.allow("retell") {
		t.Fatal("a third arrival in the same second was admitted")
	}
	// A different provider has its own bucket.
	if !l.allow("resend") {
		t.Fatal("a second provider was throttled by the first provider's storm")
	}

	// Advance one second: the bucket refills.
	now = now.Add(time.Second)
	if !l.allow("retell") {
		t.Fatal("no token available after a full second of refill")
	}
}

// A non-positive rate disables limiting: the limiter is nil and admits everything.
func TestProviderLimiterDisabled(t *testing.T) {
	l := newProviderLimiter(0, time.Now)
	for i := 0; i < 100; i++ {
		if !l.allow("retell") {
			t.Fatalf("disabled limiter refused arrival %d", i)
		}
	}
}

func TestProviderLimiterBoundsIdentityBuckets(t *testing.T) {
	l := newProviderLimiter(2, time.Now, 3)
	for _, key := range []string{"peer-1", "peer-2", "peer-3", "peer-4", "peer-5"} {
		_ = l.allow(key)
	}
	if got := len(l.buckets); got != 3 {
		t.Fatalf("bucket count = %d, want fixed cap 3", got)
	}
	// The overflow identities share one two-token burst, rather than each gaining
	// a fresh bucket by presenting another key.
	if l.allow("peer-6") {
		t.Fatal("new identity bypassed the exhausted overflow bucket")
	}
}
