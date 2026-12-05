package adaptertest

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/ingress"
)

// DedupeSpec observes an application implementation of [ingress.Dedupe]. New
// creates an isolated backing store. Reopen MUST construct a new adapter over
// that same store, modeling process reconstruction. ExpireLease advances the
// store's database clock or otherwise expires exactly the named live lease; it
// must not simply call Release.
type DedupeSpec struct {
	New         func(testing.TB) ingress.Dedupe
	Reopen      func(testing.TB, ingress.Dedupe) ingress.Dedupe
	ExpireLease func(testing.TB, ingress.Dedupe, string, string, string)
}

// RunDedupe verifies lease ownership, concurrency, process reconstruction,
// expiration, and completed-event finality.
func RunDedupe(t *testing.T, s DedupeSpec) {
	t.Helper()
	if s.New == nil || s.Reopen == nil || s.ExpireLease == nil {
		t.Fatal("adaptertest: DedupeSpec New, Reopen, and ExpireLease are required")
	}

	t.Run("lease_lifecycle_and_token_fencing", func(t *testing.T) {
		d := s.New(t)
		first := requireClaim(t, d, "provider", "event", ingress.ClaimAcquired)
		requireClaim(t, d, "provider", "event", ingress.ClaimBusy)

		// Stale or invented tokens may return an error, but must never mutate the
		// live lease.
		_ = d.Release(context.Background(), "provider", "event", "wrong-token")
		_ = d.Complete(context.Background(), "provider", "event", "wrong-token")
		requireClaim(t, d, "provider", "event", ingress.ClaimBusy)

		if err := d.Release(context.Background(), "provider", "event", first.Token); err != nil {
			t.Fatalf("release owned lease: %v", err)
		}
		second := requireClaim(t, d, "provider", "event", ingress.ClaimAcquired)
		if second.Token == first.Token {
			t.Fatalf("reacquired lease reused token %q; stale owners would not be fenced", second.Token)
		}
		_ = d.Release(context.Background(), "provider", "event", first.Token)
		requireClaim(t, d, "provider", "event", ingress.ClaimBusy)
		_ = d.Complete(context.Background(), "provider", "event", first.Token)
		requireClaim(t, d, "provider", "event", ingress.ClaimBusy)

		if err := d.Complete(context.Background(), "provider", "event", second.Token); err != nil {
			t.Fatalf("complete owned lease: %v", err)
		}
		requireClaim(t, d, "provider", "event", ingress.ClaimCompleted)
		_ = d.Release(context.Background(), "provider", "event", second.Token)
		requireClaim(t, d, "provider", "event", ingress.ClaimCompleted)
	})

	t.Run("claim_is_atomic_under_concurrency", func(t *testing.T) {
		d := s.New(t)
		start := make(chan struct{})
		results := make(chan claimResult, concurrentAttempts)
		for range concurrentAttempts {
			go func() {
				<-start
				claim, err := d.Claim(context.Background(), "provider", "concurrent")
				results <- claimResult{claim: claim, err: err}
			}()
		}
		close(start)
		acquired, busy := 0, 0
		for range concurrentAttempts {
			result := <-results
			if result.err != nil {
				t.Fatalf("concurrent Claim: %v", result.err)
			}
			switch result.claim.State {
			case ingress.ClaimAcquired:
				acquired++
				if result.claim.Token == "" {
					t.Fatal("acquired claim returned empty token")
				}
			case ingress.ClaimBusy:
				busy++
				if result.claim.Token != "" {
					t.Fatalf("busy claim leaked owner token %q", result.claim.Token)
				}
			default:
				t.Fatalf("concurrent Claim state = %q", result.claim.State)
			}
		}
		if acquired != 1 || busy != concurrentAttempts-1 {
			t.Fatalf("concurrent claims = %d acquired, %d busy; want 1 and %d", acquired, busy, concurrentAttempts-1)
		}
	})

	t.Run("lease_and_completion_survive_adapter_reconstruction", func(t *testing.T) {
		firstAdapter := s.New(t)
		claim := requireClaim(t, firstAdapter, "provider", "reopen", ingress.ClaimAcquired)
		secondAdapter := s.Reopen(t, firstAdapter)
		requireClaim(t, secondAdapter, "provider", "reopen", ingress.ClaimBusy)
		if err := secondAdapter.Complete(context.Background(), "provider", "reopen", claim.Token); err != nil {
			t.Fatalf("complete through reopened adapter: %v", err)
		}
		thirdAdapter := s.Reopen(t, secondAdapter)
		requireClaim(t, thirdAdapter, "provider", "reopen", ingress.ClaimCompleted)
	})

	t.Run("expired_lease_is_reclaimable_but_completion_is_final", func(t *testing.T) {
		d := s.New(t)
		first := requireClaim(t, d, "provider", "expires", ingress.ClaimAcquired)
		s.ExpireLease(t, d, "provider", "expires", first.Token)
		second := requireClaim(t, d, "provider", "expires", ingress.ClaimAcquired)
		if second.Token == first.Token {
			t.Fatalf("expired lease reused token %q", second.Token)
		}
		if err := d.Complete(context.Background(), "provider", "expires", second.Token); err != nil {
			t.Fatalf("complete reclaimed lease: %v", err)
		}
		s.ExpireLease(t, d, "provider", "expires", second.Token)
		requireClaim(t, d, "provider", "expires", ingress.ClaimCompleted)
	})

	t.Run("provider_event_tuple_has_no_delimiter_collision", func(t *testing.T) {
		d := s.New(t)
		requireClaim(t, d, "a", "b/c", ingress.ClaimAcquired)
		requireClaim(t, d, "a/b", "c", ingress.ClaimAcquired)
	})
}

type claimResult struct {
	claim ingress.Claim
	err   error
}

func requireClaim(t *testing.T, d ingress.Dedupe, provider, eventID string, want ingress.ClaimState) ingress.Claim {
	t.Helper()
	claim, err := d.Claim(context.Background(), provider, eventID)
	if err != nil {
		t.Fatalf("Claim %s/%s: %v", provider, eventID, err)
	}
	if claim.State != want {
		t.Fatalf("Claim %s/%s state = %q, want %q", provider, eventID, claim.State, want)
	}
	if want == ingress.ClaimAcquired && claim.Token == "" {
		t.Fatalf("Claim %s/%s acquired with empty token", provider, eventID)
	}
	if want != ingress.ClaimAcquired && claim.Token != "" {
		// Tokens for non-owners are unnecessary capability leakage. The runtime
		// ignores them, but adapters should return the minimal safe shape.
		t.Fatalf("Claim %s/%s state %q leaked token %q", provider, eventID, want, claim.Token)
	}
	return claim
}
