package storage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// listMandateEvents reads a mandate's events in sequence order for assertions.
func listMandateEvents(t *testing.T, s *Store, orgID, mandateID string) []outbox.Event {
	t.Helper()
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`select type, sequence, dedupe_key, data from events
		 where org_id=$1 and mandate_id=$2 order by sequence`, orgID, mandateID)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()
	var out []outbox.Event
	for rows.Next() {
		var ev outbox.Event
		var seq int64
		if err := rows.Scan((*string)(&ev.Type), &seq, &ev.DedupeKey, &ev.Data); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

func mandateEventSequences(t *testing.T, s *Store, mandateID string) []int64 {
	t.Helper()
	rows, err := s.pool.Query(context.Background(),
		`select sequence from events where mandate_id=$1 order by sequence`, mandateID)
	if err != nil {
		t.Fatalf("read sequences: %v", err)
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			t.Fatalf("scan sequence: %v", err)
		}
		seqs = append(seqs, n)
	}
	return seqs
}

func newEvent(orgID, mandateID string, ty outbox.Type, dedupe string) outbox.Event {
	return outbox.Event{
		OrgID:      orgID,
		Mode:       "test",
		MandateID:  mandateID,
		Type:       ty,
		Data:       json.RawMessage(`{"ok":true}`),
		OccurredAt: time.Now().UTC().Truncate(time.Microsecond),
		DedupeKey:  dedupe,
	}
}

// TestAppendEventAllocatesIncreasingSequence checks that back-to-back appends get
// increasing per-mandate sequence numbers. With no dedupe race they are also
// contiguous, but the only guarantee is that they increase. Gaps are covered by
// TestAppendEventSequenceCanHaveGaps.
func TestAppendEventAllocatesIncreasingSequence(t *testing.T) {
	s := testStore(t)
	orgID, mandateID := seedMandate(t, s)
	ctx := context.Background()

	for i, ty := range []outbox.Type{
		outbox.TypeMandateCreated,
		outbox.TypeMandateStatusChanged,
		outbox.TypeCapabilityExecutionStarted,
	} {
		if err := s.AppendEvent(ctx, newEvent(orgID, mandateID, ty, string(ty))); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	seqs := mandateEventSequences(t, s, mandateID)
	want := []int64{1, 2, 3}
	if len(seqs) != len(want) {
		t.Fatalf("sequences = %v, want %v", seqs, want)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("sequences = %v, want %v", seqs, want)
		}
	}
}

// TestAppendEventSequenceCanHaveGaps proves a gap is acceptable. It burns a
// sequence number the way a losing dedupe race does (takes a number, appends no
// row), then shows the next append jumps past it and the ascending read still
// resumes cleanly across the gap.
func TestAppendEventSequenceCanHaveGaps(t *testing.T) {
	s := testStore(t)
	orgID, mandateID := seedMandate(t, s)
	ctx := context.Background()

	if err := s.AppendEvent(ctx, newEvent(orgID, mandateID, outbox.TypeMandateCreated, "a")); err != nil {
		t.Fatalf("first append: %v", err)
	}
	// Burn one number, exactly as a losing dedupe racer does.
	if _, err := s.pool.Exec(ctx,
		`update mandate_event_seq set next_seq = next_seq + 1 where mandate_id = $1`, mandateID); err != nil {
		t.Fatalf("burn sequence: %v", err)
	}
	if err := s.AppendEvent(ctx, newEvent(orgID, mandateID, outbox.TypeMandateStatusChanged, "b")); err != nil {
		t.Fatalf("second append: %v", err)
	}

	// The sequence increases but skips the burned number.
	if got := mandateEventSequences(t, s, mandateID); len(got) != 2 || got[0] != 1 || got[1] != 3 {
		t.Fatalf("sequences = %v, want [1 3] (a gap at 2)", got)
	}

	// Resume after seq 1 still returns the event at seq 3. The gap is harmless.
	after, err := s.ListMandateEventsAsc(ctx, orgID, "test", mandateID, 1, 10)
	if err != nil {
		t.Fatalf("list after seq 1: %v", err)
	}
	if len(after) != 1 || after[0].Sequence != 3 {
		t.Fatalf("resume after seq 1 = %v, want one event at seq 3", after)
	}
}

func TestAppendEventIsIdempotentOnDedupeKey(t *testing.T) {
	s := testStore(t)
	orgID, mandateID := seedMandate(t, s)
	ctx := context.Background()

	ev := newEvent(orgID, mandateID, outbox.TypeMandateCreated, "mandate.created:"+mandateID)
	if err := s.AppendEvent(ctx, ev); err != nil {
		t.Fatalf("first append: %v", err)
	}
	// A retry of the same source change must not append a second row, and must not
	// burn a sequence number — the pre-check sees the existing event first.
	if err := s.AppendEvent(ctx, ev); err != nil {
		t.Fatalf("retry append: %v", err)
	}
	if err := s.AppendEvent(ctx, newEvent(orgID, mandateID, outbox.TypeMandateStatusChanged, "status:1")); err != nil {
		t.Fatalf("next append: %v", err)
	}

	seqs := mandateEventSequences(t, s, mandateID)
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("sequences = %v, want [1 2] (retry appends nothing, no gap)", seqs)
	}
	events := listMandateEvents(t, s, orgID, mandateID)
	if len(events) != 2 {
		t.Fatalf("event count = %d, want 2", len(events))
	}
}

func TestAppendEventPerMandateSequencesAreIndependent(t *testing.T) {
	s := testStore(t)
	orgA, mandateA := seedMandate(t, s)
	orgB, mandateB := seedMandate(t, s)
	ctx := context.Background()

	if err := s.AppendEvent(ctx, newEvent(orgA, mandateA, outbox.TypeMandateCreated, "c:a")); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, newEvent(orgB, mandateB, outbox.TypeMandateCreated, "c:b")); err != nil {
		t.Fatal(err)
	}
	// Each mandate's counter starts at 1 regardless of the other.
	if got := mandateEventSequences(t, s, mandateA); len(got) != 1 || got[0] != 1 {
		t.Errorf("mandate A sequences = %v, want [1]", got)
	}
	if got := mandateEventSequences(t, s, mandateB); len(got) != 1 || got[0] != 1 {
		t.Errorf("mandate B sequences = %v, want [1]", got)
	}
}

func TestAppendEventRejectsMalformed(t *testing.T) {
	s := testStore(t)
	orgID, mandateID := seedMandate(t, s)
	bad := newEvent(orgID, mandateID, outbox.TypeMandateCreated, "k")
	bad.Data = nil
	if err := s.AppendEvent(context.Background(), bad); err == nil {
		t.Error("append should reject an event with no payload")
	}
}
