package ingressadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// mandateEventTypes returns a mandate's event stream types in order.
func mandateEventTypes(t *testing.T, s *storage.Store, orgID, mandateID string) []string {
	t.Helper()
	events, err := s.ListMandateEventsAsc(context.Background(), orgID, "test", mandateID, 0, 100)
	if err != nil {
		t.Fatalf("list mandate events: %v", err)
	}
	types := make([]string, len(events))
	for i, ev := range events {
		types[i] = ev.Type
	}
	return types
}

// TestRecordRoutedEventEmitsReceived proves a routed inbound event announces
// external_event.received on its mandate's stream — the signal a waiting mandate's
// watcher needs — and that a redelivery is idempotent: the event appears once.
func TestRecordRoutedEventEmitsReceived(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	r := ingressadapt.NewRecorder(s, nil, nil)

	orgID, taskID := seedRunnableTask(t, s, pool)
	ev := shadway.ExternalEvent{
		Provider: "mailbox", ProviderEventID: ids.New("evt"), Capability: "mailbox",
		Kind: "mailbox.received", TaskID: taskID, CorrelationKey: "thread:t1",
		Payload: map[string]any{"from": "customer@example.com"}, ReceivedAt: time.Now().UTC(),
	}
	if err := r.Record(ctx, ev); err != nil {
		t.Fatalf("record routed: %v", err)
	}
	want := []string{"external_event.received"}
	if got := mandateEventTypes(t, s, orgID, taskID); !equalStrings(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}

	// A redelivery of the same provider event re-announces nothing.
	if err := r.Record(ctx, ev); err != nil {
		t.Fatalf("record redelivery: %v", err)
	}
	if got := mandateEventTypes(t, s, orgID, taskID); !equalStrings(got, want) {
		t.Fatalf("events after redelivery = %v, want %v", got, want)
	}
}

// TestRecordOrphanEmitsNothing proves an uncorrelated event has no mandate to
// notify: it is recorded with a null tenant and emits no public event.
func TestRecordOrphanEmitsNothing(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	r := ingressadapt.NewRecorder(s, nil, nil)

	// Seed a mandate only to have a stream to check is empty; the orphan names no task.
	orgID, mandateID := seedRunnableTask(t, s, pool)
	ev := shadway.ExternalEvent{
		Provider: "mailbox", ProviderEventID: ids.New("evt"), Capability: "mailbox",
		Kind: "mailbox.received", ReceivedAt: time.Now().UTC(),
	}
	if err := r.Record(ctx, ev); err != nil {
		t.Fatalf("record orphan: %v", err)
	}
	if got := mandateEventTypes(t, s, orgID, mandateID); len(got) != 0 {
		t.Fatalf("orphan emitted %v, want no events", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
