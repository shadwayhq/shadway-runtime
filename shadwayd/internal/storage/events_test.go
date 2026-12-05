package storage

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// insertEvent writes one event row directly, standing in for the outbox that
// lands in a later phase, so the read model has something to read.
func insertEvent(t *testing.T, s *Store, orgID, mandateID, id, typ string, seq int64, occurredAt time.Time) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(),
		`insert into events (id, org_id, mode, mandate_id, sequence, type, data, occurred_at, dedupe_key)
		 values ($1,$2,'test',$3,$4,$5,$6,$7,$8)`,
		id, orgID, mandateID, seq, typ, []byte(`{}`), occurredAt, id); err != nil {
		t.Fatalf("insert event %s: %v", id, err)
	}
}

// TestListEventsWorkspaceOrderingAndFilters proves the workspace read model:
// newest occurrence first, narrowed independently by type and by mandate, and a
// single event fetched by id — the shape the Events API depends on.
func TestListEventsWorkspaceOrderingAndFilters(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)

	base := time.Now().UTC().Truncate(time.Millisecond)
	created := ids.New("evt")
	statusChanged := ids.New("evt")
	insertEvent(t, s, orgID, mandateID, created, "mandate.created", 1, base)
	insertEvent(t, s, orgID, mandateID, statusChanged, "mandate.status_changed", 2, base.Add(time.Second))

	// Unfiltered: both events, newest occurrence first.
	all, err := s.ListEvents(ctx, orgID, "test", EventFilter{}, 10, nil, nil)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("unfiltered length = %d, want 2", len(all))
	}
	if all[0].ID != statusChanged || all[1].ID != created {
		t.Errorf("order = [%s %s], want newest (status_changed) first", all[0].ID, all[1].ID)
	}

	// Type filter narrows to the matching event only.
	byType, err := s.ListEvents(ctx, orgID, "test", EventFilter{Types: []string{"mandate.created"}}, 10, nil, nil)
	if err != nil {
		t.Fatalf("list by type: %v", err)
	}
	if len(byType) != 1 || byType[0].ID != created {
		t.Errorf("type filter = %+v, want just the created event", byType)
	}

	// Mandate filter narrows to that mandate; a different mandate yields nothing.
	byOther, err := s.ListEvents(ctx, orgID, "test", EventFilter{Mandate: ids.New("mnd")}, 10, nil, nil)
	if err != nil {
		t.Fatalf("list by other mandate: %v", err)
	}
	if len(byOther) != 0 {
		t.Errorf("other-mandate filter returned %d events, want 0", len(byOther))
	}

	// GetEvent reads one back and is scoped to org and mode.
	got, err := s.GetEvent(ctx, created, orgID, "test")
	if err != nil {
		t.Fatalf("get event: %v", err)
	}
	if got.Type != "mandate.created" || got.Sequence != 1 {
		t.Errorf("got = %+v, want the created event at sequence 1", got)
	}
	if _, err := s.GetEvent(ctx, created, orgID, "live"); err != ErrNotFound {
		t.Errorf("get in wrong mode = %v, want ErrNotFound", err)
	}
}
