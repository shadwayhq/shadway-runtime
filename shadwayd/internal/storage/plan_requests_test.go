package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

func TestPlanRequestWindowsAreAtomicAndBounded(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	limits, err := billingplan.Standard(billingplan.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	attempt := func(at time.Time) (admission.Decision, error) {
		var decision admission.Decision
		deferred := errors.New("rollback deferred windows")
		err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
			if err := q.LockPlanOrganization(ctx, org); err != nil {
				return err
			}
			var err error
			decision, err = admitPlanRequestWindows(ctx, q, org, "sandbox-v1", limits, at)
			if err != nil {
				return err
			}
			if decision.Verdict == admission.VerdictDefer {
				return deferred
			}
			return nil
		})
		if errors.Is(err, deferred) {
			err = nil
		}
		return decision, err
	}
	const callers = 30
	decisions := make([]admission.Decision, callers)
	failures := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() { defer wg.Done(); decisions[i], failures[i] = attempt(now) }()
	}
	wg.Wait()
	allowed := 0
	for i, err := range failures {
		if err != nil {
			t.Fatal(err)
		}
		if decisions[i].Verdict == admission.VerdictAllow {
			allowed++
			continue
		}
		if decisions[i].Rule != "plan_api_second" || !decisions[i].RetryAt.Equal(now.Add(time.Second)) {
			t.Fatalf("deferral=%+v", decisions[i])
		}
	}
	if allowed != 10 {
		t.Fatalf("allowed=%d, want 10", allowed)
	}
	// Rejections must not consume the minute window. Five more seconds still
	// admit ten each, reaching exactly sixty accepted requests in this minute.
	for second := 1; second <= 5; second++ {
		for range 10 {
			got, err := attempt(now.Add(time.Duration(second) * time.Second))
			if err != nil || got.Verdict != admission.VerdictAllow {
				t.Fatalf("under minute limit: %+v %v", got, err)
			}
		}
	}
	got, err := attempt(now.Add(6 * time.Second))
	if err != nil || got.Rule != "plan_api_minute" || !got.RetryAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("minute limit: %+v %v", got, err)
	}
	got, err = attempt(now.Add(time.Minute))
	if err != nil || got.Verdict != admission.VerdictAllow {
		t.Fatalf("window reset: %+v %v", got, err)
	}
	var count int
	if err := s.pool.QueryRow(ctx, `select count(*) from admission_request_windows where org_id=$1`, org).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("stored %d windows, want bounded current pair", count)
	}
}

func TestPlanRequestEnrollment(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, _, _, _ := seedAgentFor(t, s)
	if got, err := s.AdmitPlanRequest(ctx, org); err != nil || got.Verdict != admission.VerdictAllow {
		t.Fatalf("legacy: %+v %v", got, err)
	}
	if err := s.PublishStandardPlan(ctx, org, ids.New("plan"), billingplan.Sandbox, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AdmitPlanRequest(ctx, org); err != nil || got.Verdict != admission.VerdictAllow {
		t.Fatalf("enrolled: %+v %v", got, err)
	}
	var count int
	if err := s.pool.QueryRow(ctx, `select count(*) from admission_request_windows where org_id=$1`, org).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("plan ceilings not installed: windows=%d", count)
	}
}
