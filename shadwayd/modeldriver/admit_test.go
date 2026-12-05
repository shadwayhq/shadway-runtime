package modeldriver

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeDriver records how many times it was called and returns a fixed completion.
type fakeDriver struct{ calls int }

func (d *fakeDriver) Plan(context.Context, Request) (Completion, error) {
	d.calls++
	return Completion{Model: "m"}, nil
}

// An admitted call passes straight through to the vendor driver.
func TestAdmitDriverAllowsThrough(t *testing.T) {
	inner := &fakeDriver{}
	d := admitDriver{inner: inner, admit: func(context.Context, Request) (time.Duration, string, error) {
		return 0, "", nil
	}}
	if _, err := d.Plan(context.Background(), Request{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if inner.calls != 1 {
		t.Fatalf("inner calls = %d, want 1", inner.calls)
	}
}

// A deferred call never reaches the vendor and surfaces as a retriable
// rate-limited error carrying the retry hint, so the existing inference backoff
// waits and retries without new handling.
func TestAdmitDriverDeferBecomesRetriableRateLimit(t *testing.T) {
	inner := &fakeDriver{}
	d := admitDriver{inner: inner, admit: func(context.Context, Request) (time.Duration, string, error) {
		return 3 * time.Second, "rate_limited", nil
	}}

	_, err := d.Plan(context.Background(), Request{Model: "m"})
	if inner.calls != 0 {
		t.Fatalf("a deferred call reached the vendor (%d calls)", inner.calls)
	}
	var e *Error
	if !errors.As(err, &e) || e.Class != ClassRateLimited {
		t.Fatalf("err = %v, want a ClassRateLimited Error", err)
	}
	if !e.Class.Retriable() {
		t.Fatal("compute defer error is not retriable; the backoff will not retry it")
	}
	if e.RetryAfter != 3*time.Second {
		t.Fatalf("retryAfter = %v, want 3s", e.RetryAfter)
	}
}

// A hard admission error is returned as-is, and the vendor is not called.
func TestAdmitDriverErrorStops(t *testing.T) {
	inner := &fakeDriver{}
	sentinel := errors.New("no admission identity")
	d := admitDriver{inner: inner, admit: func(context.Context, Request) (time.Duration, string, error) {
		return 0, "", sentinel
	}}
	if _, err := d.Plan(context.Background(), Request{Model: "m"}); !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want the sentinel", err)
	}
	if inner.calls != 0 {
		t.Fatal("the vendor was called despite an admission error")
	}
}

// AdmitRegistry wraps every registered driver, and a nil admit leaves the registry
// untouched.
func TestAdmitRegistryWraps(t *testing.T) {
	inner := NewRegistry()
	base := &fakeDriver{}
	inner.Register("anthropic", base)

	if AdmitRegistry(inner, nil, nil) != inner {
		t.Fatal("a nil admit and a nil observe should return the registry unchanged")
	}

	deferred := false
	wrapped := AdmitRegistry(inner, func(context.Context, Request) (time.Duration, string, error) {
		deferred = true
		return time.Second, "rate_limited", nil
	}, nil)
	d, _, err := wrapped.Resolve("anthropic/claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Plan(context.Background(), Request{Model: "claude"}); err == nil {
		t.Fatal("wrapped driver did not enforce admission")
	}
	if !deferred {
		t.Fatal("admit func was not consulted through the wrapped registry")
	}
	if base.calls != 0 {
		t.Fatal("the underlying driver was called despite a defer")
	}
}

// The observer sees the outcome of a call that reached the vendor, so a breaker can
// trip and reset on real vendor health, and it is not called for a deferred call
// that never happened.
func TestAdmitDriverObservesOutcome(t *testing.T) {
	inner := &fakeDriver{}
	var observed int
	d := admitDriver{
		inner: inner,
		observe: func(_ context.Context, _ Request, err error) {
			observed++
			if err != nil {
				t.Errorf("observed err = %v, want nil for a clean call", err)
			}
		},
	}
	if _, err := d.Plan(context.Background(), Request{Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if observed != 1 {
		t.Fatalf("observed %d calls, want 1", observed)
	}

	// A deferred call never reaches the vendor, so it is not observed.
	deferring := admitDriver{
		inner: &fakeDriver{},
		admit: func(context.Context, Request) (time.Duration, string, error) {
			return time.Second, "rate_limited", nil
		},
		observe: func(context.Context, Request, error) {
			t.Fatal("observed a call the admit check deferred")
		},
	}
	if _, err := deferring.Plan(context.Background(), Request{Model: "m"}); err == nil {
		t.Fatal("deferred call did not error")
	}
}
