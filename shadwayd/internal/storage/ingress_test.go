package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/adaptertest"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// TestDedupeConformance runs the SDK's ingress.Dedupe conformance suite against
// the Postgres adapter: lease ownership, token fencing, concurrency, process
// reconstruction, expiry, and completed-event finality. Reopen returns a Store
// over the same pool (process reconstruction); ExpireLease back-dates exactly the
// named live lease so the suite exercises expiry without calling Release.
func TestDedupeConformance(t *testing.T) {
	s := testStore(t)
	// The conformance suite reuses fixed (provider, event) keys, and the dedupe
	// state machine is durable, so each New must start from a clean slate — the
	// Postgres analogue of the in-memory spec's "isolated backing store". Reopen
	// preserves the rows (process reconstruction).
	adaptertest.RunDedupe(t, adaptertest.DedupeSpec{
		New: func(t testing.TB) ingress.Dedupe {
			if _, err := s.pool.Exec(context.Background(), "truncate ingress_dedupe"); err != nil {
				t.Fatalf("reset ingress_dedupe: %v", err)
			}
			return s
		},
		Reopen: func(_ testing.TB, d ingress.Dedupe) ingress.Dedupe { return d },
		ExpireLease: func(t testing.TB, _ ingress.Dedupe, provider, eventID, _ string) {
			if _, err := s.pool.Exec(context.Background(),
				`update ingress_dedupe set lease_expires_at = now() - interval '1 hour'
				 where provider = $1 and provider_event_id = $2`, provider, eventID); err != nil {
				t.Fatalf("expire lease: %v", err)
			}
		},
	})
}

// TestIngressRecorderConformance runs the SDK's insert-once conformance suite
// against the Postgres external_events adapter: a retried route records once and
// never overwrites the first payload, and distinct (provider, event id) tuples
// stay distinct.
func TestIngressRecorderConformance(t *testing.T) {
	s := testStore(t)
	adaptertest.RunIngressRecorder(t, adaptertest.IngressRecorderSpec{
		New:    func(testing.TB) ingress.Recorder { return s },
		Reopen: func(_ testing.TB, r ingress.Recorder) ingress.Recorder { return r },
		Count: func(ctx context.Context, _ ingress.Recorder, provider, eventID string) (int, error) {
			var n int
			err := s.pool.QueryRow(ctx,
				`select count(*) from external_events where provider = $1 and provider_event_id = $2`,
				provider, eventID).Scan(&n)
			return n, err
		},
		Fingerprint: func(ctx context.Context, _ ingress.Recorder, provider, eventID string) (string, error) {
			var fp string
			err := s.pool.QueryRow(ctx,
				`select payload->>'fingerprint' from external_events where provider = $1 and provider_event_id = $2`,
				provider, eventID).Scan(&fp)
			return fp, err
		},
	})
}

// TestCorrelationLookupIsInsertOnce proves the outbound-to-task link is scoped by
// tenant and never disturbed by a replay: a re-put of the same key keeps the
// original task, and a foreign scope does not resolve.
func TestCorrelationLookupIsInsertOnce(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	const capability, key = "email", "message:re_1"
	if err := s.PutCorrelation(ctx, orgID, "test", capability, key, taskID); err != nil {
		t.Fatalf("put correlation: %v", err)
	}
	// A replayed send must not repoint the correlation.
	if err := s.PutCorrelation(ctx, orgID, "test", capability, key, "other-task"); err != nil {
		t.Fatalf("re-put correlation: %v", err)
	}
	got, err := s.LookupCorrelation(ctx, orgID, "test", capability, key)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if got != taskID {
		t.Fatalf("lookup = %q, want original task %q", got, taskID)
	}

	// Another mode is a distinct tenant scope: the key does not resolve there.
	if _, err := s.LookupCorrelation(ctx, orgID, "live", capability, key); err == nil {
		t.Fatal("correlation must not resolve across modes")
	}
}

// TestRecordScopedEventFillsTenant proves a routed record carries its resolved
// org and mode while the port path (an orphan) records neither.
func TestRecordScopedEventFillsTenant(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	// Insert-once on (provider, event id) means fixed ids would keep a prior run's
	// row; fresh ids each run keep the assertions honest.
	routedID := ids.New("evt")
	orphanID := ids.New("evt")
	routed := shadway.ExternalEvent{
		Provider: "email", ProviderEventID: routedID, Capability: "email",
		Kind: "email.delivered", TaskID: taskID, ReceivedAt: time.Now().UTC(),
	}
	received := outbox.Event{
		OrgID: orgID, Mode: "test", MandateID: mandateID,
		Type:       outbox.TypeExternalEventReceived,
		Data:       []byte(`{"external_event":{"type":"email.delivered","payload":{},"received_at":"2026-08-19T12:00:00Z"}}`),
		OccurredAt: routed.ReceivedAt, DedupeKey: "external_event.received:email:" + routedID,
	}
	if err := s.RecordScopedEvent(ctx, orgID, "test", routed, received); err != nil {
		t.Fatalf("record scoped: %v", err)
	}
	orphan := shadway.ExternalEvent{
		Provider: "email", ProviderEventID: orphanID, Capability: "email",
		Kind: "email.delivered", ReceivedAt: time.Now().UTC(),
	}
	if err := s.Record(ctx, orphan); err != nil {
		t.Fatalf("record orphan: %v", err)
	}

	var org, mode *string
	if err := s.pool.QueryRow(ctx,
		`select org_id, mode from external_events where provider = 'email' and provider_event_id = $1`, routedID,
	).Scan(&org, &mode); err != nil {
		t.Fatalf("read routed: %v", err)
	}
	if org == nil || *org != orgID || mode == nil || *mode != "test" {
		t.Fatalf("routed tenant = (%v,%v), want (%s,test)", derefStr(org), derefStr(mode), orgID)
	}
	if err := s.pool.QueryRow(ctx,
		`select org_id, mode from external_events where provider = 'email' and provider_event_id = $1`, orphanID,
	).Scan(&org, &mode); err != nil {
		t.Fatalf("read orphan: %v", err)
	}
	if org != nil || mode != nil {
		t.Fatalf("orphan tenant = (%v,%v), want (nil,nil)", derefStr(org), derefStr(mode))
	}
}
