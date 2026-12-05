package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// deliverMine runs one delivery pass that delivers only this test's wakes (the
// shared database may hold other tests' rows) and fails those named in fail.
func deliverMine(t *testing.T, s *Store, now time.Time, workflowID string, fail bool) []WorkflowWake {
	t.Helper()
	var got []WorkflowWake
	_, _, err := s.DeliverWorkflowWakes(context.Background(), now, 1000, func(_ context.Context, w WorkflowWake) error {
		if w.WorkflowID != workflowID {
			return ErrWakeSkipped
		}
		got = append(got, w)
		if fail {
			return errors.New("workflow not started yet")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestWorkflowWakeOutbox proves the outbox keeps DBOS's send contract: one
// row per (workflow, topic, idempotency key) with the first payload winning, a
// delivered wake is gone, and a failed one waits out its backoff.
func TestWorkflowWakeOutbox(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	wf := ids.New("mnd")
	first := WorkflowWake{WorkflowID: wf, Topic: "approval:1", IdempotencyKey: "apr_1", Payload: []byte(`{"approved":true}`)}
	second := first
	second.Payload = []byte(`{"approved":false}`)
	for _, w := range []WorkflowWake{first, second} {
		if err := s.EnqueueWorkflowWake(ctx, w); err != nil {
			t.Fatal(err)
		}
	}

	// Claim an hour ahead: another package's worker test sharing this database
	// may already have deferred the row by a few seconds.
	now := time.Now().UTC().Add(time.Hour)
	got := deliverMine(t, s, now, wf, true)
	if len(got) != 1 || string(got[0].Payload) != `{"approved": true}` {
		t.Fatalf("claimed %+v, want the one first-payload wake", got)
	}
	// Failed once: not due again until its backoff passes.
	if got := deliverMine(t, s, now.Add(500*time.Millisecond), wf, false); len(got) != 0 {
		t.Fatalf("redelivered inside the backoff: %+v", got)
	}
	got = deliverMine(t, s, now.Add(10*time.Minute), wf, false)
	if len(got) != 1 || got[0].Attempts < 1 {
		t.Fatalf("after backoff = %+v, want one wake with a failed attempt recorded", got)
	}
	if got := deliverMine(t, s, now.Add(2*time.Hour), wf, false); len(got) != 0 {
		t.Fatalf("a delivered wake came back: %+v", got)
	}
}

// TestWorkflowWakeConcurrentDrainers proves workers draining at once never
// deliver the same wake twice.
func TestWorkflowWakeConcurrentDrainers(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	wf := ids.New("mnd")
	const n = 50
	for i := 0; i < n; i++ {
		if err := s.EnqueueWorkflowWake(ctx, WorkflowWake{
			WorkflowID: wf, Topic: "await", IdempotencyKey: fmt.Sprintf("evt_%d", i), Payload: []byte(`{}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	var (
		mu   sync.Mutex
		seen = make(map[string]int, n)
		wg   sync.WaitGroup
	)
	// Each drainer passes until every wake of this test has been delivered.
	// Rows other tests left in the shared table are skipped, so a batch can be
	// full without progress; bound the passes instead of trusting "more".
	delivered := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(seen)
	}
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pass := 0; pass < 500 && delivered() < n; pass++ {
				_, _, err := s.DeliverWorkflowWakes(ctx, time.Now().UTC().Add(time.Hour), 20, func(_ context.Context, wk WorkflowWake) error {
					if wk.WorkflowID != wf {
						return ErrWakeSkipped
					}
					mu.Lock()
					seen[wk.IdempotencyKey]++
					mu.Unlock()
					return nil
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("delivered %d distinct wakes, want %d", len(seen), n)
	}
	for key, c := range seen {
		if c != 1 {
			t.Fatalf("wake %s delivered %d times", key, c)
		}
	}
}

// TestWorkflowWakeNotifies proves an enqueued wake notifies workers at commit.
func TestWorkflowWakeNotifies(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	l, err := s.Listen(ctx, discardLogger(), ChannelWorkflowWakeRequested)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	wf := ids.New("mnd")
	// Nothing delivers this row; remove it so no worker test retries it.
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `delete from workflow_wakes where workflow_id = $1`, wf)
	})
	if err := s.EnqueueWorkflowWake(ctx, WorkflowWake{
		WorkflowID: wf, Topic: "await", IdempotencyKey: "k", Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	recvMatching(t, l.Notifications(), ChannelWorkflowWakeRequested, "")
}
