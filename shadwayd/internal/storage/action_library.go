package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// WorkspaceAction is one of a workspace's own graph actions as the Actions
// page lists it: its current revision, and the job that made it when a job
// did.
type WorkspaceAction struct {
	ID                    string
	Name                  string
	Status                string
	Revision              int32
	Title                 string
	Description           string
	Apps                  []string
	ContractVersion       int32
	ImplementationVersion int32
	CreatedAt             time.Time
	UpdatedAt             time.Time
	// MadeByMandate is the job whose step made the action, empty when a
	// person or code did; MadeByJob names it and MadeReason is the job's
	// reason.
	MadeByMandate string
	MadeByJob     string
	MadeReason    string
}

// ActionRuns counts one action's runs. LastMandate and LastJob name the job
// of the newest run.
type ActionRuns struct {
	Count       int64
	Succeeded   int64
	Failed      int64
	LastAt      time.Time
	LastMandate string
	LastJob     string
}

// ActionJobUse is how often one job ran an action.
type ActionJobUse struct {
	MandateID string
	Job       string
	Status    string
	Runs      int64
	LastAt    time.Time
}

// ActionChange is one revision of an action and who made it.
type ActionChange struct {
	Revision              int32
	ContractVersion       int32
	ImplementationVersion int32
	Summary               string
	Request               string
	Reason                string
	MandateID             string
	Job                   string
	CreatedBy             string
	CreatedByName         string
	CreatedAt             time.Time
}

// ListWorkspaceActions reads a workspace's own graph actions, newest first.
// A non-empty capabilityID reads that one only.
func (s *Store) ListWorkspaceActions(ctx context.Context, orgID, mode, capabilityID string) ([]WorkspaceAction, error) {
	rows, err := s.q.ListWorkspaceActions(ctx, sqlcgen.ListWorkspaceActionsParams{
		OrgID: orgID, Mode: mode, CapabilityID: strPtrOrNil(capabilityID),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list workspace actions: %w", err)
	}
	out := make([]WorkspaceAction, len(rows))
	for i, r := range rows {
		out[i] = WorkspaceAction{
			ID: r.ID, Name: r.Name, Status: r.Status, Revision: r.CurrentRevision,
			Title: r.Title, Description: r.Description, Apps: r.Apps,
			ContractVersion: derefInt32(r.ContractVersion), ImplementationVersion: derefInt32(r.ImplementationVersion),
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
			MadeByMandate: derefStr(r.MadeByMandate), MadeByJob: r.MadeByJob, MadeReason: r.MadeReason,
		}
	}
	return out, nil
}

// ActionRunStats counts the runs of a workspace's actions by capability id.
// A non-empty capabilityID counts that one only.
func (s *Store) ActionRunStats(ctx context.Context, orgID, mode, capabilityID string) (map[string]ActionRuns, error) {
	rows, err := s.q.ActionRunStats(ctx, sqlcgen.ActionRunStatsParams{
		OrgID: orgID, Mode: mode, CapabilityID: strPtrOrNil(capabilityID),
	})
	if err != nil {
		return nil, fmt.Errorf("storage: count action runs: %w", err)
	}
	out := make(map[string]ActionRuns, len(rows))
	for _, r := range rows {
		out[r.CapabilityID] = ActionRuns{
			Count: r.Runs, Succeeded: r.Succeeded, Failed: r.Failed,
			LastAt: r.LastAt, LastMandate: derefStr(r.LastMandate), LastJob: r.LastJob,
		}
	}
	return out, nil
}

// ActionRunsByJob counts one action's runs per job, most recently used first.
func (s *Store) ActionRunsByJob(ctx context.Context, capabilityID, orgID, mode string, limit int32) ([]ActionJobUse, error) {
	rows, err := s.q.ActionRunsByJob(ctx, sqlcgen.ActionRunsByJobParams{
		CapabilityID: capabilityID, OrgID: orgID, Mode: mode, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: count runs of %s by job: %w", capabilityID, err)
	}
	out := make([]ActionJobUse, len(rows))
	for i, r := range rows {
		out[i] = ActionJobUse{MandateID: r.MandateID, Job: r.Job, Status: r.Status, Runs: r.Runs, LastAt: r.LastAt}
	}
	return out, nil
}

// ListActionChanges reads an action's revisions newest first, with who made
// each.
func (s *Store) ListActionChanges(ctx context.Context, capabilityID, orgID, mode string, limit int32) ([]ActionChange, error) {
	rows, err := s.q.ListActionChanges(ctx, sqlcgen.ListActionChangesParams{
		CapabilityID: capabilityID, OrgID: orgID, Mode: mode, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list changes of %s: %w", capabilityID, err)
	}
	out := make([]ActionChange, len(rows))
	for i, r := range rows {
		out[i] = ActionChange{
			Revision: r.Revision, ContractVersion: derefInt32(r.ContractVersion), ImplementationVersion: derefInt32(r.ImplementationVersion),
			Summary: r.Summary, Request: r.Request, Reason: r.Reason,
			MandateID: derefStr(r.MandateID), Job: r.Job,
			CreatedBy: r.CreatedBy, CreatedByName: r.CreatedByName, CreatedAt: r.CreatedAt,
		}
	}
	return out, nil
}
