package adaptertest

import (
	"context"
	"fmt"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
)

// concurrentAttempts also sizes the result channels below: one buffered slot per
// spawned goroutine guarantees no producer blocks (and none can leak) even when
// the receiving test fails before draining every result.
const concurrentAttempts = 16

type sinkHarness[T any] struct {
	new         func(testing.TB) T
	reopen      func(testing.TB, T) T
	write       func(context.Context, T, string, string, string) error
	count       func(context.Context, T, string, string) (int, error)
	fingerprint func(context.Context, T, string, string) (string, error)
	tupleKey    bool
}

func runSink[T any](t *testing.T, h sinkHarness[T]) {
	t.Helper()
	if h.new == nil || h.reopen == nil || h.write == nil || h.count == nil || h.fingerprint == nil {
		t.Fatal("adaptertest: New, Reopen, Count, and Fingerprint are required")
	}

	t.Run("sequential_retry_is_insert_once", func(t *testing.T) {
		adapter := h.new(t)
		mustWrite(t, h, adapter, "scope", "logical-id", "first")
		mustWrite(t, h, adapter, "scope", "logical-id", "first")
		assertStoredOnce(t, h, adapter, "scope", "logical-id", "first")
	})

	t.Run("conflicting_retry_never_replaces_original", func(t *testing.T) {
		adapter := h.new(t)
		mustWrite(t, h, adapter, "scope", "conflict-id", "first")
		// Implementations may report an identity conflict or idempotently retain
		// the first write. Either way, the immutable original must win.
		_ = h.write(context.Background(), adapter, "scope", "conflict-id", "conflicting-retry")
		assertStoredOnce(t, h, adapter, "scope", "conflict-id", "first")
	})

	t.Run("concurrent_retry_is_insert_once", func(t *testing.T) {
		adapter := h.new(t)
		start := make(chan struct{})
		errs := make(chan error, concurrentAttempts)
		for range concurrentAttempts {
			go func() {
				<-start
				errs <- h.write(context.Background(), adapter, "scope", "concurrent-id", "same")
			}()
		}
		close(start)
		for range concurrentAttempts {
			if err := <-errs; err != nil {
				t.Fatalf("concurrent write: %v", err)
			}
		}
		assertStoredOnce(t, h, adapter, "scope", "concurrent-id", "same")
	})

	t.Run("dedupe_survives_adapter_reconstruction", func(t *testing.T) {
		first := h.new(t)
		mustWrite(t, h, first, "scope", "reopen-id", "first")
		second := h.reopen(t, first)
		mustWrite(t, h, second, "scope", "reopen-id", "first")
		assertStoredOnce(t, h, second, "scope", "reopen-id", "first")
	})

	t.Run("distinct_identities_remain_distinct", func(t *testing.T) {
		adapter := h.new(t)
		mustWrite(t, h, adapter, "scope", "id-1", "one")
		mustWrite(t, h, adapter, "scope", "id-2", "two")
		assertStoredOnce(t, h, adapter, "scope", "id-1", "one")
		assertStoredOnce(t, h, adapter, "scope", "id-2", "two")
	})

	if h.tupleKey {
		t.Run("same_id_in_distinct_scopes_remains_distinct", func(t *testing.T) {
			adapter := h.new(t)
			mustWrite(t, h, adapter, "scope-a", "shared-id", "left")
			mustWrite(t, h, adapter, "scope-b", "shared-id", "right")
			assertStoredOnce(t, h, adapter, "scope-a", "shared-id", "left")
			assertStoredOnce(t, h, adapter, "scope-b", "shared-id", "right")
		})

		t.Run("tuple_identity_has_no_delimiter_collision", func(t *testing.T) {
			adapter := h.new(t)
			mustWrite(t, h, adapter, "a", "b/c", "left")
			mustWrite(t, h, adapter, "a/b", "c", "right")
			assertStoredOnce(t, h, adapter, "a", "b/c", "left")
			assertStoredOnce(t, h, adapter, "a/b", "c", "right")
		})
	} else {
		t.Run("global_identity_survives_scope_changes", func(t *testing.T) {
			adapter := h.new(t)
			mustWrite(t, h, adapter, "scope-a", "global-id", "first")
			_ = h.write(context.Background(), adapter, "scope-b", "global-id", "conflicting-retry")
			assertStoredOnce(t, h, adapter, "scope-a", "global-id", "first")
		})
	}
}

func mustWrite[T any](t *testing.T, h sinkHarness[T], adapter T, scope, id, payload string) {
	t.Helper()
	if err := h.write(context.Background(), adapter, scope, id, payload); err != nil {
		t.Fatalf("write (%q, %q): %v", scope, id, err)
	}
}

func assertStoredOnce[T any](t *testing.T, h sinkHarness[T], adapter T, scope, id, wantPayload string) {
	t.Helper()
	ctx := context.Background()
	count, err := h.count(ctx, adapter, scope, id)
	if err != nil {
		t.Fatalf("count (%q, %q): %v", scope, id, err)
	}
	if count != 1 {
		t.Fatalf("count (%q, %q) = %d, want 1", scope, id, count)
	}
	got, err := h.fingerprint(ctx, adapter, scope, id)
	if err != nil {
		t.Fatalf("fingerprint (%q, %q): %v", scope, id, err)
	}
	if got != wantPayload {
		t.Fatalf("fingerprint (%q, %q) = %q, want original %q", scope, id, got, wantPayload)
	}
}

// AgentRecorderSpec observes an application implementation of [agent.Recorder].
// Reopen MUST construct a new adapter instance over the same backing store as
// current. Count returns the number of durable rows for (taskID, eventID), and
// Fingerprint returns the originally stored Event.Note.
type AgentRecorderSpec struct {
	New         func(testing.TB) agent.Recorder
	Reopen      func(testing.TB, agent.Recorder) agent.Recorder
	Count       func(context.Context, agent.Recorder, string, string) (int, error)
	Fingerprint func(context.Context, agent.Recorder, string, string) (string, error)
}

// RunAgentRecorder verifies durable insert-once behavior for audit events.
func RunAgentRecorder(t *testing.T, s AgentRecorderSpec) {
	t.Helper()
	runSink(t, sinkHarness[agent.Recorder]{
		new: s.New, reopen: s.Reopen, count: s.Count, fingerprint: s.Fingerprint, tupleKey: true,
		write: func(ctx context.Context, r agent.Recorder, taskID, eventID, payload string) error {
			return r.Record(ctx, taskID, agent.Event{ID: eventID, Note: payload})
		},
	})
}

// ContextRecorderSpec observes an application implementation of
// [agent.ContextRecorder]. Reopen MUST use the same backing store. Count returns
// rows for the globally unique contextID (taskID is supplied as useful query
// context), and Fingerprint returns Prompt.Meta["fingerprint"] from the
// originally stored context.
type ContextRecorderSpec struct {
	New         func(testing.TB) agent.ContextRecorder
	Reopen      func(testing.TB, agent.ContextRecorder) agent.ContextRecorder
	Count       func(context.Context, agent.ContextRecorder, string, string) (int, error)
	Fingerprint func(context.Context, agent.ContextRecorder, string, string) (string, error)
}

// RunContextRecorder verifies durable insert-once behavior for compiled context.
func RunContextRecorder(t *testing.T, s ContextRecorderSpec) {
	t.Helper()
	runSink(t, sinkHarness[agent.ContextRecorder]{
		new: s.New, reopen: s.Reopen, count: s.Count, fingerprint: s.Fingerprint,
		write: func(ctx context.Context, r agent.ContextRecorder, taskID, contextID, payload string) error {
			return r.RecordContext(ctx, agent.CompiledContext{
				ID: contextID, TaskID: taskID,
				Prompt: shadway.Prompt{Meta: map[string]string{"fingerprint": payload}},
			})
		},
	})
}

// IngressRecorderSpec observes an application implementation of
// [ingress.Recorder]. Reopen MUST use the same backing store. Count returns rows
// for (provider, providerEventID), and Fingerprint returns Payload["fingerprint"]
// from the originally stored event.
type IngressRecorderSpec struct {
	New         func(testing.TB) ingress.Recorder
	Reopen      func(testing.TB, ingress.Recorder) ingress.Recorder
	Count       func(context.Context, ingress.Recorder, string, string) (int, error)
	Fingerprint func(context.Context, ingress.Recorder, string, string) (string, error)
}

// RunIngressRecorder verifies durable insert-once behavior for inbound events.
func RunIngressRecorder(t *testing.T, s IngressRecorderSpec) {
	t.Helper()
	runSink(t, sinkHarness[ingress.Recorder]{
		new: s.New, reopen: s.Reopen, count: s.Count, fingerprint: s.Fingerprint, tupleKey: true,
		write: func(ctx context.Context, r ingress.Recorder, provider, eventID, payload string) error {
			return r.Record(ctx, shadway.ExternalEvent{
				Provider: provider, ProviderEventID: eventID, Capability: "adaptertest",
				Kind: "adaptertest.received", Payload: map[string]any{"fingerprint": payload},
			})
		},
	})
}

// NotifierSpec observes an application implementation of [shadway.Notifier].
// Reopen MUST use the same backing store. Count returns the number of human-
// visible deliveries for idempotencyKey, and Fingerprint returns the body of the
// first delivery. These observers should query the fake delivery backend, not
// merely the notifier's outbox table.
type NotifierSpec struct {
	New         func(testing.TB) shadway.Notifier
	Reopen      func(testing.TB, shadway.Notifier) shadway.Notifier
	Count       func(context.Context, shadway.Notifier, string) (int, error)
	Fingerprint func(context.Context, shadway.Notifier, string) (string, error)
}

// RunNotifier verifies at-most-once human-visible delivery across retries.
func RunNotifier(t *testing.T, s NotifierSpec) {
	t.Helper()
	runSink(t, sinkHarness[shadway.Notifier]{
		new: s.New, reopen: s.Reopen,
		count: func(ctx context.Context, n shadway.Notifier, _, key string) (int, error) {
			if s.Count == nil {
				return 0, fmt.Errorf("adaptertest: Count is required")
			}
			return s.Count(ctx, n, key)
		},
		fingerprint: func(ctx context.Context, n shadway.Notifier, _, key string) (string, error) {
			if s.Fingerprint == nil {
				return "", fmt.Errorf("adaptertest: Fingerprint is required")
			}
			return s.Fingerprint(ctx, n, key)
		},
		write: func(ctx context.Context, n shadway.Notifier, _, key, payload string) error {
			return n.Notify(ctx, shadway.Notification{IdempotencyKey: key, Channel: "adaptertest", Body: payload})
		},
	})
}

// WakerSpec observes an application implementation of [ingress.Waker]. Reopen
// MUST use the same backing store. Count returns deliveries for (taskID,
// messageID), and Fingerprint returns Signal.Note from the first delivery.
type WakerSpec struct {
	New         func(testing.TB) ingress.Waker
	Reopen      func(testing.TB, ingress.Waker) ingress.Waker
	Count       func(context.Context, ingress.Waker, string, string) (int, error)
	Fingerprint func(context.Context, ingress.Waker, string, string) (string, error)
}

// RunWaker verifies durable at-most-once signal delivery across retries.
func RunWaker(t *testing.T, s WakerSpec) {
	t.Helper()
	runSink(t, sinkHarness[ingress.Waker]{
		new: s.New, reopen: s.Reopen, count: s.Count, fingerprint: s.Fingerprint, tupleKey: true,
		write: func(_ context.Context, w ingress.Waker, taskID, messageID, payload string) error {
			return w.Wake(taskID, "adaptertest", messageID, agent.Signal{Note: payload})
		},
	})
}
