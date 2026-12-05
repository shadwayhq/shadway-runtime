package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func wsEvent(typ, subject, dedupe string) WorkspaceEventInput {
	return WorkspaceEventInput{
		Type: typ, SubjectType: SubjectAutomation, SubjectID: subject,
		Data: []byte(`{"automation":"` + subject + `","status":"active"}`), DedupeKey: dedupe, OccurredAt: time.Now(),
	}
}

// TestWorkspaceEventsSequenceAndDedupe proves sequence numbers rise per
// workspace and mode, a repeated dedupe key appends nothing, and each
// workspace and mode reads only its own events.
func TestWorkspaceEventsSequenceAndDedupe(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgA, orgB := seedOrg(t, s), seedOrg(t, s)

	if err := s.AppendWorkspaceEvents(ctx, orgA, "test",
		wsEvent("automation.created", "mnd_a", "a1"),
		wsEvent("automation.paused", "mnd_a", "a2"),
	); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.AppendWorkspaceEvents(ctx, orgA, "test", wsEvent("automation.paused", "mnd_a", "a2")); err != nil {
		t.Fatalf("append duplicate: %v", err)
	}
	if err := s.AppendWorkspaceEvents(ctx, orgA, "live", wsEvent("automation.created", "mnd_live", "l1")); err != nil {
		t.Fatalf("append live: %v", err)
	}
	if err := s.AppendWorkspaceEvents(ctx, orgB, "test", wsEvent("automation.created", "mnd_b", "b1")); err != nil {
		t.Fatalf("append other org: %v", err)
	}

	evs, err := s.ListWorkspaceEvents(ctx, orgA, "test", WorkspaceEventFilter{}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Sequence <= evs[1].Sequence {
		t.Fatalf("test events = %+v, want two newest first", evs)
	}
	if evs[1].Sequence != 1 || evs[0].Sequence != 2 {
		t.Errorf("sequences = %d, %d, want 2, 1", evs[0].Sequence, evs[1].Sequence)
	}
	live, err := s.ListWorkspaceEvents(ctx, orgA, "live", WorkspaceEventFilter{}, 10, 0)
	if err != nil || len(live) != 1 || live[0].Sequence != 1 || live[0].SubjectID != "mnd_live" {
		t.Fatalf("live events = %+v, %v", live, err)
	}
	if _, err := s.GetWorkspaceEvent(ctx, evs[0].ID, orgB, "test"); err == nil {
		t.Fatal("another workspace read an event")
	}
	// The duplicate took a sequence number and left a gap, which is allowed.
	if err := s.AppendWorkspaceEvents(ctx, orgA, "test", wsEvent("automation.resumed", "mnd_a", "a3")); err != nil {
		t.Fatal(err)
	}
	after, err := s.WorkspaceEventsAfter(ctx, orgA, "test", 2, 10)
	if err != nil || len(after) != 1 || after[0].Sequence <= 2 || after[0].Type != "automation.resumed" {
		t.Fatalf("after 2 = %+v, %v", after, err)
	}
	filtered, err := s.ListWorkspaceEvents(ctx, orgA, "test", WorkspaceEventFilter{Type: "automation.paused"}, 10, 0)
	if err != nil || len(filtered) != 1 {
		t.Fatalf("type filter = %+v, %v", filtered, err)
	}
	older, err := s.ListWorkspaceEvents(ctx, orgA, "test", WorkspaceEventFilter{}, 10, 2)
	if err != nil || len(older) != 1 || older[0].Sequence != 1 {
		t.Fatalf("before 2 = %+v, %v", older, err)
	}
}

// TestWorkspaceEventsConcurrentProducers proves concurrent producers in one
// workspace never share a sequence number.
func TestWorkspaceEventsConcurrentProducers(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID := seedOrg(t, s)
	const producers = 12
	var wg sync.WaitGroup
	errs := make(chan error, producers)
	for i := range producers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.AppendWorkspaceEvents(ctx, orgID, "test", wsEvent("automation.created", "mnd", fmt.Sprintf("k%d", i)))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	evs, err := s.ListWorkspaceEvents(ctx, orgID, "test", WorkspaceEventFilter{}, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for _, e := range evs {
		if seen[e.Sequence] {
			t.Fatalf("sequence %d handed out twice", e.Sequence)
		}
		seen[e.Sequence] = true
	}
	if len(evs) != producers {
		t.Fatalf("events = %d, want %d", len(evs), producers)
	}
}
