package ingress_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
)

var ref = time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)

// --- Fakes (mutex-guarded: the dedupe race test hits them concurrently) ------

type providerEventKey struct {
	provider string
	eventID  string
}

type wakeDeliveryKey struct {
	taskID    string
	messageID string
}

// memDedupe implements the claim/complete/release state machine under a mutex.
// It has no clock because tests release every failed claim explicitly; production
// implementations additionally reclaim expired leases as the interface requires.
type memDedupe struct {
	mu          sync.Mutex
	states      map[providerEventKey]ingress.Claim
	next        int
	claimErr    error
	completeErr error
	// completeCommitErr simulates a committed completion whose acknowledgement
	// was lost: Complete changes durable state and then reports an error.
	completeCommitErr error
	releaseErr        error
}

type fixedClaimDedupe struct{ claim ingress.Claim }

func (d fixedClaimDedupe) Claim(context.Context, string, string) (ingress.Claim, error) {
	return d.claim, nil
}

func (fixedClaimDedupe) Complete(context.Context, string, string, string) error { return nil }
func (fixedClaimDedupe) Release(context.Context, string, string, string) error  { return nil }

func (d *memDedupe) Claim(_ context.Context, provider, eventID string) (ingress.Claim, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.claimErr != nil {
		return ingress.Claim{}, d.claimErr
	}
	if d.states == nil {
		d.states = map[providerEventKey]ingress.Claim{}
	}
	key := providerEventKey{provider: provider, eventID: eventID}
	if current, ok := d.states[key]; ok {
		return ingress.Claim{State: current.State}, nil
	}
	d.next++
	claim := ingress.Claim{State: ingress.ClaimAcquired, Token: fmt.Sprintf("lease-%d", d.next)}
	d.states[key] = ingress.Claim{State: ingress.ClaimBusy, Token: claim.Token}
	return claim, nil
}

func (d *memDedupe) Complete(_ context.Context, provider, eventID, token string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.completeErr != nil {
		err := d.completeErr
		d.completeErr = nil
		return err
	}
	key := providerEventKey{provider: provider, eventID: eventID}
	if current := d.states[key]; current.State != ingress.ClaimBusy || current.Token != token {
		return errors.New("complete without owned lease")
	}
	d.states[key] = ingress.Claim{State: ingress.ClaimCompleted}
	if d.completeCommitErr != nil {
		err := d.completeCommitErr
		d.completeCommitErr = nil
		return err
	}
	return nil
}

func (d *memDedupe) Release(_ context.Context, provider, eventID, token string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.releaseErr != nil {
		return d.releaseErr
	}
	key := providerEventKey{provider: provider, eventID: eventID}
	if current := d.states[key]; current.State == ingress.ClaimBusy && current.Token == token {
		delete(d.states, key)
	}
	return nil
}

// mapCorrelator resolves keys against a fixed key->task table, first match
// wins — the shape a real app-side lookup has.
type mapCorrelator struct {
	byKey map[string]string
	err   error
}

type flakyCorrelator struct {
	mu       sync.Mutex
	byKey    map[string]string
	failOnce error
}

func (c *flakyCorrelator) Correlate(_ context.Context, _ string, keys []string) (string, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failOnce != nil {
		err := c.failOnce
		c.failOnce = nil
		return "", "", err
	}
	for _, key := range keys {
		if taskID, ok := c.byKey[key]; ok {
			return taskID, key, nil
		}
	}
	return "", "", nil
}

func (c mapCorrelator) Correlate(_ context.Context, _ string, keys []string) (string, string, error) {
	if c.err != nil {
		return "", "", c.err
	}
	for _, k := range keys {
		if task, ok := c.byKey[k]; ok {
			return task, k, nil
		}
	}
	return "", "", nil
}

type memRecorder struct {
	mu       sync.Mutex
	events   []shadway.ExternalEvent
	byID     map[providerEventKey]int
	err      error
	failOnce error
}

func (r *memRecorder) Record(_ context.Context, ev shadway.ExternalEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	if r.failOnce != nil {
		err := r.failOnce
		r.failOnce = nil
		return err
	}
	if r.byID == nil {
		r.byID = map[providerEventKey]int{}
	}
	key := providerEventKey{provider: ev.Provider, eventID: ev.ProviderEventID}
	if _, ok := r.byID[key]; ok {
		return nil
	}
	r.byID[key] = len(r.events)
	r.events = append(r.events, ev)
	return nil
}

func (r *memRecorder) all() []shadway.ExternalEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

type wakeCall struct {
	taskID, topic, messageID string
	sig                      agent.Signal
}

type memWaker struct {
	mu       sync.Mutex
	calls    []wakeCall
	seen     map[wakeDeliveryKey]bool
	err      error
	failOnce error
}

func (w *memWaker) Wake(taskID, topic, messageID string, sig agent.Signal) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if w.failOnce != nil {
		err := w.failOnce
		w.failOnce = nil
		return err
	}
	if w.seen == nil {
		w.seen = map[wakeDeliveryKey]bool{}
	}
	key := wakeDeliveryKey{taskID: taskID, messageID: messageID}
	if w.seen[key] {
		return nil
	}
	w.seen[key] = true
	w.calls = append(w.calls, wakeCall{taskID: taskID, topic: topic, messageID: messageID, sig: sig})
	return nil
}

func (w *memWaker) all() []wakeCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

// --- Harness -----------------------------------------------------------------

type fixture struct {
	router   *ingress.Router
	dedupe   *memDedupe
	recorder *memRecorder
	waker    *memWaker
}

func newFixture(t *testing.T, correlator ingress.Correlator) *fixture {
	t.Helper()
	f := &fixture{dedupe: &memDedupe{}, recorder: &memRecorder{}, waker: &memWaker{}}
	router, err := ingress.New(ingress.Deps{
		Correlator: correlator,
		Dedupe:     f.dedupe,
		Recorder:   f.recorder,
		Waker:      f.waker,
	})
	if err != nil {
		t.Fatalf("ingress.New: %v", err)
	}
	f.router = router
	return f
}

// replyEvent is the canonical routed case: an inbound email whose thread ID
// correlates to a task.
func replyEvent() ingress.RawEvent {
	return ingress.RawEvent{
		Provider:        "mailer",
		ProviderEventID: "evt-1",
		Capability:      "email",
		Kind:            "email.received",
		CorrelationKeys: []string{"thread-9", "from:supplier@example.com"},
		Payload:         map[string]any{"subject": "Re: quote", "snippet": "We can do $3.90"},
		Proof:           "raw/msg-1",
		ReceivedAt:      ref,
	}
}

// --- Tests -------------------------------------------------------------------

func TestNewRequiresAllDeps(t *testing.T) {
	t.Parallel()
	if _, err := ingress.New(ingress.Deps{}); err == nil {
		t.Fatal("expected an error for missing dependencies")
	}
}

// TestRouteHappyPath proves the whole pipeline: the event is correlated,
// recorded with its resolution, and the task woken on its stable await topic
// with the event riding the signal.
func TestRouteHappyPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})

	disp, err := f.router.Route(context.Background(), replyEvent())
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if disp != ingress.DispositionRouted {
		t.Fatalf("disposition = %s, want routed", disp)
	}

	events := f.recorder.all()
	if len(events) != 1 {
		t.Fatalf("recorded %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.TaskID != "task-1" || ev.CorrelationKey != "thread-9" {
		t.Errorf("recorded event resolution = (%q, %q), want (task-1, thread-9)", ev.TaskID, ev.CorrelationKey)
	}
	if ev.Provider != "mailer" || ev.ProviderEventID != "evt-1" {
		t.Errorf("recorded event identity = (%q, %q), want (mailer, evt-1)", ev.Provider, ev.ProviderEventID)
	}
	if ev.Kind != "email.received" || ev.Capability != "email" || ev.Proof != "raw/msg-1" {
		t.Errorf("recorded event lost fields: %+v", ev)
	}

	wakes := f.waker.all()
	if len(wakes) != 1 {
		t.Fatalf("woke %d times, want 1", len(wakes))
	}
	w := wakes[0]
	if w.taskID != "task-1" || w.topic != agent.AwaitTopic("task-1") {
		t.Errorf("woke (%q, %q), want (task-1, %q)", w.taskID, w.topic, agent.AwaitTopic("task-1"))
	}
	if w.messageID == "" {
		t.Error("wake carried no idempotency message ID")
	}
	if kind, _ := w.sig.Data["kind"].(string); kind != "email.received" {
		t.Errorf("signal kind = %q, want the event kind", kind)
	}
}

// TestDuplicateDeliveryWakesOnce is the at-least-once contract: the same
// provider event delivered twice is recorded once and wakes once.
func TestDuplicateDeliveryWakesOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})

	if _, err := f.router.Route(context.Background(), replyEvent()); err != nil {
		t.Fatalf("first Route: %v", err)
	}
	disp, err := f.router.Route(context.Background(), replyEvent())
	if err != nil {
		t.Fatalf("second Route: %v", err)
	}
	if disp != ingress.DispositionDuplicate {
		t.Fatalf("second disposition = %s, want duplicate", disp)
	}
	if got := len(f.recorder.all()); got != 1 {
		t.Errorf("recorded %d events, want 1", got)
	}
	if got := len(f.waker.all()); got != 1 {
		t.Errorf("woke %d times, want 1", got)
	}
}

// TestOrphanIsRecordedNotDropped: an uncorrelatable event must leave a durable
// trace (with empty TaskID) and wake nothing.
func TestOrphanIsRecordedNotDropped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{byKey: map[string]string{}})

	disp, err := f.router.Route(context.Background(), replyEvent())
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if disp != ingress.DispositionOrphaned {
		t.Fatalf("disposition = %s, want orphaned", disp)
	}
	events := f.recorder.all()
	if len(events) != 1 {
		t.Fatalf("recorded %d events, want 1 (the orphan)", len(events))
	}
	if events[0].TaskID != "" {
		t.Errorf("orphan TaskID = %q, want empty", events[0].TaskID)
	}
	if len(f.waker.all()) != 0 {
		t.Error("an orphaned event must wake nothing")
	}
}

// TestValidation: an event the pipeline cannot dedupe or classify is rejected
// before any port runs.
func TestValidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{})

	mutations := map[string]func(*ingress.RawEvent){
		"missing provider":          func(r *ingress.RawEvent) { r.Provider = "" },
		"missing provider event id": func(r *ingress.RawEvent) { r.ProviderEventID = "" },
		"missing capability":        func(r *ingress.RawEvent) { r.Capability = "" },
		"missing kind":              func(r *ingress.RawEvent) { r.Kind = "" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			raw := replyEvent()
			mutate(&raw)
			if _, err := f.router.Route(context.Background(), raw); err == nil {
				t.Error("expected a validation error")
			}
		})
	}
	if len(f.recorder.all()) != 0 || len(f.waker.all()) != 0 {
		t.Error("validation failures must not reach the recorder or waker")
	}
}

// TestPortFailuresPropagate: infrastructure errors surface to the caller (so
// the webhook edge can 5xx and the provider retries) and the pipeline stops at
// the failed stage — no wake rides on a failed record.
func TestPortFailuresPropagate(t *testing.T) {
	t.Parallel()
	boom := errors.New("infrastructure down")

	t.Run("dedupe", func(t *testing.T) {
		f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
		f.dedupe.claimErr = boom
		if _, err := f.router.Route(context.Background(), replyEvent()); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the dedupe failure", err)
		}
	})
	t.Run("correlator", func(t *testing.T) {
		f := newFixture(t, mapCorrelator{err: boom})
		if _, err := f.router.Route(context.Background(), replyEvent()); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the correlator failure", err)
		}
		if len(f.recorder.all()) != 0 {
			t.Error("a failed correlation must record nothing")
		}
	})
	t.Run("recorder", func(t *testing.T) {
		f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
		f.recorder.err = boom
		if _, err := f.router.Route(context.Background(), replyEvent()); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the recorder failure", err)
		}
		if len(f.waker.all()) != 0 {
			t.Error("no wake may ride on a failed record")
		}
	})
	t.Run("waker", func(t *testing.T) {
		f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
		f.waker.err = boom
		_, err := f.router.Route(context.Background(), replyEvent())
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the waker failure", err)
		}
		if len(f.recorder.all()) != 1 {
			t.Error("the event must already be durable when the wake fails")
		}
	})
}

// TestEveryPartialFailureRemainsRetryable is the regression proof for the old
// mark-first hole. Correlation, recording, waking, and completion may each fail
// after a claim; a provider retry must still finish the event, while idempotent
// recording and waking ensure a partially successful first attempt is not
// duplicated.
func TestEveryPartialFailureRemainsRetryable(t *testing.T) {
	t.Parallel()
	boom := errors.New("transient infrastructure failure")

	tests := []struct {
		name  string
		setup func(*fixture)
		corr  func() ingress.Correlator
	}{
		{
			name: "correlation",
			corr: func() ingress.Correlator {
				return &flakyCorrelator{byKey: map[string]string{"thread-9": "task-1"}, failOnce: boom}
			},
		},
		{
			name:  "recording",
			setup: func(f *fixture) { f.recorder.failOnce = boom },
		},
		{
			name:  "waking",
			setup: func(f *fixture) { f.waker.failOnce = boom },
		},
		{
			name:  "completion acknowledgement",
			setup: func(f *fixture) { f.dedupe.completeErr = boom },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			corr := ingress.Correlator(mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
			if tc.corr != nil {
				corr = tc.corr()
			}
			f := newFixture(t, corr)
			if tc.setup != nil {
				tc.setup(f)
			}

			if _, err := f.router.Route(context.Background(), replyEvent()); !errors.Is(err, boom) {
				t.Fatalf("first Route error = %v, want transient failure", err)
			}
			disp, err := f.router.Route(context.Background(), replyEvent())
			if err != nil {
				t.Fatalf("retry Route: %v", err)
			}
			if disp != ingress.DispositionRouted {
				t.Fatalf("retry disposition = %s, want routed", disp)
			}
			if got := len(f.recorder.all()); got != 1 {
				t.Fatalf("recorded %d logical events across retry, want 1", got)
			}
			if got := len(f.waker.all()); got != 1 {
				t.Fatalf("delivered %d logical wakes across retry, want 1", got)
			}
			disp, err = f.router.Route(context.Background(), replyEvent())
			if err != nil || disp != ingress.DispositionDuplicate {
				t.Fatalf("completed redelivery = (%s, %v), want duplicate", disp, err)
			}
		})
	}
}

func TestLiveClaimReturnsRetryableInProgress(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
	raw := replyEvent()
	claim, err := f.dedupe.Claim(context.Background(), raw.Provider, raw.ProviderEventID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.router.Route(context.Background(), raw); !errors.Is(err, ingress.ErrEventInProgress) {
		t.Fatalf("Route error = %v, want ErrEventInProgress", err)
	}
	if err := f.dedupe.Release(context.Background(), raw.Provider, raw.ProviderEventID, claim.Token); err != nil {
		t.Fatal(err)
	}
	if disp, err := f.router.Route(context.Background(), raw); err != nil || disp != ingress.DispositionRouted {
		t.Fatalf("Route after release = (%s, %v), want routed", disp, err)
	}
}

func TestInvalidClaimShapesFailBeforeProcessing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		claim ingress.Claim
	}{
		{name: "acquired_without_token", claim: ingress.Claim{State: ingress.ClaimAcquired}},
		{name: "busy_leaks_owner_token", claim: ingress.Claim{State: ingress.ClaimBusy, Token: "stolen"}},
		{name: "completed_leaks_owner_token", claim: ingress.Claim{State: ingress.ClaimCompleted, Token: "stolen"}},
		{name: "unknown_state", claim: ingress.Claim{State: "corrupt"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &memRecorder{}
			waker := &memWaker{}
			router, err := ingress.New(ingress.Deps{
				Correlator: mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}},
				Dedupe:     fixedClaimDedupe{claim: tc.claim},
				Recorder:   recorder,
				Waker:      waker,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := router.Route(context.Background(), replyEvent()); err == nil {
				t.Fatal("Route accepted an invalid claim shape")
			}
			if got := len(recorder.all()); got != 0 {
				t.Fatalf("invalid claim recorded %d events, want 0", got)
			}
			if got := len(waker.all()); got != 0 {
				t.Fatalf("invalid claim delivered %d wakes, want 0", got)
			}
		})
	}
}

func TestLostCompletionAcknowledgementRemainsCompleted(t *testing.T) {
	t.Parallel()
	boom := errors.New("completion acknowledgement lost")
	f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})
	f.dedupe.completeCommitErr = boom

	if _, err := f.router.Route(context.Background(), replyEvent()); !errors.Is(err, boom) {
		t.Fatalf("first Route error = %v, want acknowledgement failure", err)
	}
	// Route attempts Release after any Complete error. The completed state must
	// win over that stale lease token, so the provider retry observes a duplicate
	// instead of replaying already-successful work.
	disp, err := f.router.Route(context.Background(), replyEvent())
	if err != nil || disp != ingress.DispositionDuplicate {
		t.Fatalf("retry Route = (%s, %v), want duplicate", disp, err)
	}
	if got := len(f.recorder.all()); got != 1 {
		t.Fatalf("recorded %d logical events, want 1", got)
	}
	if got := len(f.waker.all()); got != 1 {
		t.Fatalf("delivered %d logical wakes, want 1", got)
	}
}

// TestConcurrentDuplicatesWakeOnce drives the same event through the router
// from many goroutines at once — the TOCTOU case the atomic Claim contract
// exists for. Exactly one delivery may win; overlapping callers receive a
// retryable in-progress result and later redeliveries observe completion.
func TestConcurrentDuplicatesWakeOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mapCorrelator{byKey: map[string]string{"thread-9": "task-1"}})

	const n = 16
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = f.router.Route(context.Background(), replyEvent())
		}()
	}
	wg.Wait()
	if got := len(f.waker.all()); got != 1 {
		t.Errorf("woke %d times under concurrent duplicate delivery, want exactly 1", got)
	}
	if got := len(f.recorder.all()); got != 1 {
		t.Errorf("recorded %d events under concurrent duplicate delivery, want exactly 1", got)
	}
}
