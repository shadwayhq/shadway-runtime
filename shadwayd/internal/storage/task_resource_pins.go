package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// TaskResourcePin fixes which managed resource a task uses for one capability, so
// every wake of a running mandate resolves to the same sender or mailbox even as
// newer resources provision.
type TaskResourcePin struct {
	TaskID     string
	Capability string
	ResourceID string
	CreatedAt  time.Time
}

// GetTaskResourcePin reads a task's pin for a capability, or ErrNotFound when the
// task has not been pinned yet (its first execution does the pinning).
func (s *Store) GetTaskResourcePin(ctx context.Context, taskID, capability string) (TaskResourcePin, error) {
	row, err := s.q.GetTaskResourcePin(ctx, sqlcgen.GetTaskResourcePinParams{TaskID: taskID, Capability: capability})
	if errors.Is(err, pgx.ErrNoRows) {
		return TaskResourcePin{}, ErrNotFound
	}
	if err != nil {
		return TaskResourcePin{}, fmt.Errorf("storage: get task resource pin %s/%s: %w", taskID, capability, err)
	}
	return taskResourcePinFromRow(row), nil
}

// PutTaskResourcePin pins resourceID to (task, capability) on first selection and
// returns the surviving pin. Insert-once: two loads racing to pin converge on the
// row that landed first, so a task never ends up with two resources for one
// capability. A later call with a different resource is a no-op — reassignment is
// an explicit operator act, not an implicit re-selection.
func (s *Store) PutTaskResourcePin(ctx context.Context, taskID, capability, resourceID string) (TaskResourcePin, error) {
	row, err := s.q.PutTaskResourcePin(ctx, sqlcgen.PutTaskResourcePinParams{
		TaskID: taskID, Capability: capability, ResourceID: resourceID,
	})
	if err != nil {
		return TaskResourcePin{}, fmt.Errorf("storage: put task resource pin %s/%s: %w", taskID, capability, err)
	}
	return taskResourcePinFromRow(row), nil
}

func taskResourcePinFromRow(row sqlcgen.TaskResourcePin) TaskResourcePin {
	return TaskResourcePin{
		TaskID: row.TaskID, Capability: row.Capability,
		ResourceID: row.ResourceID, CreatedAt: row.CreatedAt,
	}
}
