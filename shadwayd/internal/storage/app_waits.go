package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Kinds of app wait.
const (
	// AppWaitReconnect waits for an app whose sign-in stopped working.
	AppWaitReconnect = "reconnect"
	// AppWaitConnect waits for an app nobody has connected yet.
	AppWaitConnect = "connect"
)

// AppWait is an operation paused until an app is connected.
type AppWait struct {
	OperationID string
	TaskID      string
	ConnectorID string
	Kind        string
	Status      string
	Since       time.Time
}

// WaitForApp records that an operation waits on an app. The driver pauses the
// operation after recording it; connecting the app resumes it.
func (s *Store) WaitForApp(ctx context.Context, operationID, orgID, mode, connectorID, kind string) error {
	err := s.q.UpsertAppWait(ctx, sqlcgen.UpsertAppWaitParams{
		OperationID: operationID, OrgID: orgID, Mode: mode, ConnectorID: connectorID, Kind: kind,
	})
	if err != nil {
		return fmt.Errorf("storage: record wait for %s: %w", connectorID, err)
	}
	return nil
}

// AppWaits lists the operations waiting on apps, oldest first.
func (s *Store) AppWaits(ctx context.Context, orgID, mode string) ([]AppWait, error) {
	rows, err := s.q.ListAppWaits(ctx, sqlcgen.ListAppWaitsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list app waits: %w", err)
	}
	out := make([]AppWait, len(rows))
	for i, r := range rows {
		out[i] = AppWait{
			OperationID: r.OperationID, TaskID: deref(r.TaskID), ConnectorID: r.ConnectorID,
			Kind: r.Kind, Status: r.Status, Since: r.CreatedAt,
		}
	}
	return out, nil
}

// resumeAppWaiters resumes every paused operation waiting on an app, now
// that it is connected. It is unfenced, like the expiry sweep: the operation
// row lock serializes it against the driver. An operation that has not paused
// yet is left to its driver, which finds the app connected.
func resumeAppWaiters(ctx context.Context, q *sqlcgen.Queries, orgID, mode, connectorID string) error {
	ids, err := q.TakeAppWaits(ctx, sqlcgen.TakeAppWaitsParams{OrgID: orgID, Mode: mode, ConnectorID: connectorID})
	if err != nil {
		return fmt.Errorf("storage: take app waits: %w", err)
	}
	for _, id := range ids {
		cur, err := q.GetOperationForUpdate(ctx, id)
		if err != nil {
			return fmt.Errorf("storage: lock operation %s: %w", id, err)
		}
		if cur.Status != OpPaused {
			continue
		}
		summary := "The app is connected again; picking up where it left off."
		data, _ := json.Marshal(map[string]any{"operation": cur.ID, "connector": connectorID})
		adv := OpAdvance{Status: OpRunning, ProgressSummary: &summary, Events: []OpEventWrite{{Kind: "operation.resumed", Data: data}}}
		if _, err := q.UpdateOperation(ctx, advanceParams(cur, OpRunning, adv)); err != nil {
			return fmt.Errorf("storage: resume operation %s: %w", cur.ID, err)
		}
		if err := appendEvents(ctx, q, cur.ID, cur.AuthorityVersion, adv.Events); err != nil {
			return err
		}
	}
	return nil
}
