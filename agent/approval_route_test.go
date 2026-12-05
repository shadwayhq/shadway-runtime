package agent_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/scheduler"
)

// routeObserver is a hosted approval store in miniature: it records how the
// loop applied a no-answer rule and reports a scripted state back.
type routeObserver struct {
	mu        sync.Mutex
	expired   []time.Time
	extended  []time.Time
	skippedAt []time.Time
	// skipState is what SkipApproval reports; empty means "skipped".
	skipState string
	// onExtend runs on each extension, before the state is reported.
	onExtend func(n int)
}

func (o *routeObserver) ExpireApproval(_ context.Context, _ string, at time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.expired = append(o.expired, at)
	return nil
}

func (o *routeObserver) ExtendApproval(_ context.Context, _ string, until time.Time) (string, error) {
	o.mu.Lock()
	o.extended = append(o.extended, until)
	n := len(o.extended)
	hook := o.onExtend
	o.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return agent.ApprovalStatePending, nil
}

func (o *routeObserver) SkipApproval(_ context.Context, _ string, at time.Time) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.skippedAt = append(o.skippedAt, at)
	if o.skipState != "" {
		return o.skipState, nil
	}
	return agent.ApprovalStateSkipped, nil
}

func (o *routeObserver) snapshot() (expired, extended, skipped []time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]time.Time(nil), o.expired...), append([]time.Time(nil), o.extended...), append([]time.Time(nil), o.skippedAt...)
}

// routedOfferTask pauses on an over-cap offer, as cancelTask does, under a
// signed catch-all route.
func routedOfferTask(route shadway.ApprovalRoute) (agent.Task, []agent.Plan) {
	task := cancelTask()
	task.Mandate.Approvals = shadway.ApprovalRouting{Routes: []shadway.ApprovalRoute{route}}
	plans := []agent.Plan{{Actions: []shadway.ProposedAction{{
		Name: "browser.accept_offer", Params: map[string]any{"amount_minor": float64(1000)},
	}}}}
	return task, plans
}

func finance() shadway.Assignee {
	return shadway.Assignee{Kind: shadway.AssigneeRole, Ref: "wrl_finance"}
}

func lastActionNote(t *testing.T, events []agent.Event) string {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == agent.EventActionDenied || events[i].Kind == agent.EventActionExecuted {
			return events[i].Note
		}
	}
	t.Fatal("no action event recorded")
	return ""
}

// A routed pause waits for the route's own timeout, not the global default,
// and tells the application who to ask.
func TestRoutedPauseUsesTheRouteTimeoutAndCarriesTheRoute(t *testing.T) {
	t.Parallel()
	observer := new(routeObserver)
	task, plans := routedOfferTask(shadway.ApprovalRoute{Assignee: finance(), Timeout: 80 * time.Millisecond})
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{ApprovalTimeout: time.Hour},
		func(d *agent.Deps) { d.ApprovalObserver = observer })
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused (no on-timeout rule)", out)
	}
	expired, _, _ := observer.snapshot()
	if len(expired) != 1 || !expired[0].Equal(ref.Add(80*time.Millisecond)) {
		t.Fatalf("expired = %v, want once at the route timeout", expired)
	}
	note, _ := h.notifier.waitForOne(time.Second)
	if note.Meta["expires_at"] != ref.Add(80*time.Millisecond).UTC().Format(time.RFC3339Nano) {
		t.Fatalf("expires_at = %q", note.Meta["expires_at"])
	}
	var route shadway.ApprovalRoute
	if err := json.Unmarshal([]byte(note.Meta["route"]), &route); err != nil || route.Assignee != finance() {
		t.Fatalf("route meta = %q (%v)", note.Meta["route"], err)
	}
}

// Skip never approves: the action does not run, the task carries on, and the
// planner is told why.
func TestSkipOnTimeoutDeclinesAndContinues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		route    shadway.ApprovalRoute
		wantNote string
	}{
		{
			name:     "skip",
			route:    shadway.ApprovalRoute{Assignee: finance(), Timeout: 50 * time.Millisecond, OnTimeout: shadway.OnTimeoutSkip},
			wantNote: "skipped: no answer within 50ms",
		},
		{
			name: "fallback",
			route: shadway.ApprovalRoute{Assignee: finance(), Timeout: 50 * time.Millisecond,
				OnTimeout: shadway.OnTimeoutFallback, Fallback: "Ask the vendor to hold the price."},
			wantNote: "skipped, use the fallback instead: Ask the vendor to hold the price.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			observer := new(routeObserver)
			task, plans := routedOfferTask(tc.route)
			h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{},
				func(d *agent.Deps) { d.ApprovalObserver = observer })
			out, err := h.start(t, "task-1").GetResult()
			if err != nil {
				t.Fatal(err)
			}
			if out.Status == agent.StatusPaused {
				t.Fatalf("outcome = %+v; a skipped approval must not pause the task", out)
			}
			if calls := h.executor.calls(); len(calls) != 0 {
				t.Fatalf("a skipped action executed: %+v", calls)
			}
			expired, _, skipped := observer.snapshot()
			if len(expired) != 0 || len(skipped) != 1 || !skipped[0].Equal(ref.Add(50*time.Millisecond)) {
				t.Fatalf("expired = %v, skipped = %v", expired, skipped)
			}
			if got := lastActionNote(t, h.recorder.all()); got != tc.wantNote {
				t.Fatalf("note = %q, want %q", got, tc.wantNote)
			}
		})
	}
}

// When a person's answer reaches the request just before the skip rule, the
// answer wins: the loop collects it instead of skipping.
func TestSkipLosesTheRaceToAHumanAnswer(t *testing.T) {
	t.Parallel()
	observer := &routeObserver{skipState: agent.ApprovalStateApproved}
	task, plans := routedOfferTask(shadway.ApprovalRoute{Assignee: finance(), Timeout: 50 * time.Millisecond, OnTimeout: shadway.OnTimeoutSkip})
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{},
		func(d *agent.Deps) { d.ApprovalObserver = observer })
	handle := h.start(t, "task-1")
	note, ok := h.notifier.waitForOne(10 * time.Second)
	if !ok {
		t.Fatal("no approval notification")
	}
	// The answer lands after the first wait ended, as a racing approval would.
	time.Sleep(150 * time.Millisecond)
	if err := scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{
		Approved: true, ActionDigest: note.Meta["action_digest"],
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.GetResult(); err != nil {
		t.Fatal(err)
	}
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Fatalf("executor calls = %d, want the approved action to run once", len(calls))
	}
}

// "Keep waiting" extends the request instead of giving up, and an answer in a
// later window still runs the action.
func TestWaitOnTimeoutExtendsUntilAnswered(t *testing.T) {
	t.Parallel()
	observer := new(routeObserver)
	task, plans := routedOfferTask(shadway.ApprovalRoute{Assignee: finance(), Timeout: 60 * time.Millisecond, OnTimeout: shadway.OnTimeoutWait})
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{},
		func(d *agent.Deps) { d.ApprovalObserver = observer })
	var once sync.Once
	observer.onExtend = func(n int) {
		if n < 2 {
			return
		}
		once.Do(func() {
			note, _ := h.notifier.waitForOne(time.Second)
			go func() {
				_ = scheduler.Wake(h.rt, "task-1", note.Meta["resume_topic"], agent.Signal{
					Approved: true, ActionDigest: note.Meta["action_digest"],
				})
			}()
		})
	}
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status == agent.StatusPaused {
		t.Fatalf("outcome = %+v; keep-waiting paused the task", out)
	}
	expired, extended, _ := observer.snapshot()
	if len(expired) != 0 || len(extended) < 2 {
		t.Fatalf("expired = %v, extended = %v", expired, extended)
	}
	if !extended[0].Equal(ref.Add(120*time.Millisecond)) || !extended[1].Equal(ref.Add(180*time.Millisecond)) {
		t.Fatalf("extensions = %v, want one timeout window each", extended)
	}
	if calls := h.executor.calls(); len(calls) != 1 {
		t.Fatalf("executor calls = %d, want the approved action to run once", len(calls))
	}
	if got := lastActionNote(t, h.recorder.all()); !strings.HasPrefix(got, "human approved") {
		t.Fatalf("note = %q", got)
	}
}

// Keep-waiting stops at the mandate's authority cutoff: no answer after it
// could authorize anything, so the request expires and the task pauses.
func TestWaitOnTimeoutStopsAtTheAuthorityCutoff(t *testing.T) {
	t.Parallel()
	observer := new(routeObserver)
	task, plans := routedOfferTask(shadway.ApprovalRoute{Assignee: finance(), Timeout: 40 * time.Millisecond, OnTimeout: shadway.OnTimeoutWait})
	task.Mandate.ExpiresAt = ref.Add(100 * time.Millisecond)
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{},
		func(d *agent.Deps) { d.ApprovalObserver = observer })
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused at the cutoff", out)
	}
	expired, extended, _ := observer.snapshot()
	if len(extended) != 2 || !extended[1].Equal(ref.Add(100*time.Millisecond)) {
		t.Fatalf("extended = %v, want two windows capped at the cutoff", extended)
	}
	if len(expired) != 1 || !expired[0].Equal(ref.Add(100*time.Millisecond)) {
		t.Fatalf("expired = %v, want once at the cutoff", expired)
	}
}

// An observer that predates routing leaves a routed pause on the plain
// expire-and-pause path rather than guessing.
func TestRoutedPauseWithoutRouteObserverExpires(t *testing.T) {
	t.Parallel()
	observer := new(recordingApprovalObserver)
	task, plans := routedOfferTask(shadway.ApprovalRoute{Assignee: finance(), Timeout: 50 * time.Millisecond, OnTimeout: shadway.OnTimeoutSkip})
	h := newHarnessWith(t, task, plans, fixedClock{ref}, agent.Config{},
		func(d *agent.Deps) { d.ApprovalObserver = observer })
	out, err := h.start(t, "task-1").GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != agent.StatusPaused {
		t.Fatalf("outcome = %+v, want paused", out)
	}
	if _, at := observer.result(); !at.Equal(ref.Add(50 * time.Millisecond)) {
		t.Fatalf("expired at %s", at)
	}
}
