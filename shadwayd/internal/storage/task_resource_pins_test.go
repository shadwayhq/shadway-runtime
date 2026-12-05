package storage

import (
	"context"
	"errors"
	"testing"
)

// TestTaskResourcePinIsStable proves the pin fixes a task's resource on first
// selection: a later put with a different resource is a no-op, so a running
// mandate's sender never flips even as newer resources provision. Reassignment is
// an explicit operator act, not an implicit re-selection.
func TestTaskResourcePinIsStable(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	first := seedResource(t, s, orgID, "sender-1")
	second := seedResource(t, s, orgID, "sender-2")

	if _, err := s.GetTaskResourcePin(ctx, taskID, "email"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpinned task = %v, want ErrNotFound", err)
	}
	pinned, err := s.PutTaskResourcePin(ctx, taskID, "email", first)
	if err != nil {
		t.Fatal(err)
	}
	if pinned.ResourceID != first {
		t.Fatalf("pin = %s, want %s", pinned.ResourceID, first)
	}
	// A newer resource does not repin a running task.
	repin, err := s.PutTaskResourcePin(ctx, taskID, "email", second)
	if err != nil {
		t.Fatal(err)
	}
	if repin.ResourceID != first {
		t.Fatalf("repin flipped resource to %s; the first pin must stand", repin.ResourceID)
	}
	got, err := s.GetTaskResourcePin(ctx, taskID, "email")
	if err != nil || got.ResourceID != first {
		t.Fatalf("get pin = %+v err %v", got, err)
	}
}

func seedResource(t *testing.T, s *Store, orgID, key string) string {
	t.Helper()
	row, err := s.CreateManagedResource(context.Background(), NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "email_sender",
		Provider: "email", IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("seed resource %s: %v", key, err)
	}
	return row.ID
}
