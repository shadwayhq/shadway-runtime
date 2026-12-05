package admission

import (
	"context"
	"sync"
	"testing"
	"time"
)

// countingLoader records how often the resolver actually reloads, so a test can
// prove the cache serves repeats and drops on expiry or invalidation.
type countingLoader struct {
	mu    sync.Mutex
	calls int
}

func (l *countingLoader) Load(_ context.Context, _, _ string) ([]PolicyDocument, int64, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return nil, 0, "polrev_x", nil
}

func (l *countingLoader) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

func TestResolverCachesUntilExpiryOrInvalidate(t *testing.T) {
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	loader := &countingLoader{}
	r := NewResolver(loader, clock, 30*time.Second)
	ctx := context.Background()

	if _, err := r.Effective(ctx, "org", "live"); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if _, err := r.Effective(ctx, "org", "live"); err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if loader.count() != 1 {
		t.Fatalf("a cached policy must not reload: got %d loads", loader.count())
	}

	// A different org and mode is a distinct cache entry.
	if _, err := r.Effective(ctx, "org", "test"); err != nil {
		t.Fatalf("other mode resolve: %v", err)
	}
	if loader.count() != 2 {
		t.Fatalf("a distinct org/mode must load its own policy: got %d loads", loader.count())
	}

	// Past the TTL the entry recompiles.
	now = now.Add(31 * time.Second)
	if _, err := r.Effective(ctx, "org", "live"); err != nil {
		t.Fatalf("post-expiry resolve: %v", err)
	}
	if loader.count() != 3 {
		t.Fatalf("an expired entry must reload: got %d loads", loader.count())
	}

	// Invalidate drops the entry so the next resolve reloads at once, before the TTL.
	r.Invalidate("org", "live")
	if _, err := r.Effective(ctx, "org", "live"); err != nil {
		t.Fatalf("post-invalidate resolve: %v", err)
	}
	if loader.count() != 4 {
		t.Fatalf("an invalidated entry must reload immediately: got %d loads", loader.count())
	}
}
