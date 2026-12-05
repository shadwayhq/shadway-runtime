package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// TaskAction is an action a job has found, resolved to the revision it runs.
type TaskAction struct {
	Name     string
	Revision CapabilityRevision
}

// ActionCandidate is a published workspace action a job may find.
type ActionCandidate struct {
	Name     string
	Revision CapabilityRevision
}

// Reliability is how an action's recent firings ended.
type Reliability struct {
	Completed int
	Finished  int
}

// AddTaskAction records an action a job added, at a contract version.
// Adding one the job already has changes nothing.
func (s *Store) AddTaskAction(ctx context.Context, taskID, orgID, mode, capabilityID, name string, contractVersion int32) error {
	if err := s.q.AddTaskAction(ctx, sqlcgen.AddTaskActionParams{
		TaskID: taskID, OrgID: orgID, Mode: mode, CapabilityID: capabilityID, Name: name, ContractVersion: contractVersion,
	}); err != nil {
		return fmt.Errorf("storage: add action %s to task %s: %w", name, taskID, err)
	}
	return nil
}

// AdoptTaskContract moves a job to a newer contract version of an action it
// has. adopted is false when the job does not have the action or already runs
// that contract or a newer one.
func (s *Store) AdoptTaskContract(ctx context.Context, taskID, capabilityID string, contractVersion int32, at time.Time) (adopted bool, err error) {
	n, err := s.q.AdoptTaskContract(ctx, sqlcgen.AdoptTaskContractParams{
		ContractVersion: contractVersion, AdoptedAt: &at, TaskID: taskID, CapabilityID: capabilityID,
	})
	if err != nil {
		return false, fmt.Errorf("storage: adopt contract %d for task %s: %w", contractVersion, taskID, err)
	}
	return n == 1, nil
}

// TaskActions lists the actions a job has found, each at the newest
// implementation of its contract whose apps are within the job's reach.
func (s *Store) TaskActions(ctx context.Context, taskID string) ([]TaskAction, error) {
	rows, err := s.q.ListTaskActionImplementations(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("storage: list actions of task %s: %w", taskID, err)
	}
	out := make([]TaskAction, len(rows))
	for i, r := range rows {
		out[i] = TaskAction{Name: r.Name, Revision: revisionFromRow(r.CapabilityRevision)}
	}
	return out, nil
}

// ActionCandidates lists the workspace's published actions with a contract,
// at their current revisions. A query narrows them to the best limit matches
// by name and description; an empty query lists them all.
func (s *Store) ActionCandidates(ctx context.Context, orgID, mode, query string, limit int32) ([]ActionCandidate, error) {
	var out []ActionCandidate
	if query == "" {
		rows, err := s.q.ListActionCandidates(ctx, sqlcgen.ListActionCandidatesParams{OrgID: orgID, Mode: mode})
		if err != nil {
			return nil, fmt.Errorf("storage: list action candidates: %w", err)
		}
		for _, r := range rows {
			out = append(out, ActionCandidate{Name: r.Name, Revision: revisionFromRow(r.CapabilityRevision)})
		}
		return out, nil
	}
	rows, err := s.q.SearchActionCandidates(ctx, sqlcgen.SearchActionCandidatesParams{OrgID: orgID, Mode: mode, Query: query, PageLimit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: search action candidates: %w", err)
	}
	for _, r := range rows {
		out = append(out, ActionCandidate{Name: r.Name, Revision: revisionFromRow(r.CapabilityRevision)})
	}
	return out, nil
}

// ActionReliability reads how each action's firings of the last 90 days
// ended, by capability id.
func (s *Store) ActionReliability(ctx context.Context, orgID string, capabilityIDs []string) (map[string]Reliability, error) {
	rows, err := s.q.ActionReliability(ctx, sqlcgen.ActionReliabilityParams{OrgID: orgID, CapabilityIds: capabilityIDs})
	if err != nil {
		return nil, fmt.Errorf("storage: action reliability: %w", err)
	}
	out := make(map[string]Reliability, len(rows))
	for _, r := range rows {
		out[derefStr(r.CapabilityID)] = Reliability{Completed: int(r.Completed), Finished: int(r.Finished)}
	}
	return out, nil
}

// JobAction is an action a job made or ran, as its feed shows it.
type JobAction struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	Title                 string `json:"title"`
	Revision              int32  `json:"revision"`
	ContractVersion       int32  `json:"contract_version"`
	ImplementationVersion int32  `json:"implementation_version"`
	// PreviousRevision is the revision the job ran before, on action.used
	// when the job moves to a newer one.
	PreviousRevision *int32 `json:"previous_revision,omitempty"`
}

// jobAction describes a revision of an action for a job's feed.
func jobAction(name string, rev CapabilityRevision) JobAction {
	title := rev.Title
	if title == "" {
		title = name
	}
	return JobAction{
		ID: rev.CapabilityID, Name: name, Title: title, Revision: rev.Revision,
		ContractVersion: rev.ContractVersion, ImplementationVersion: rev.ImplementationVersion,
	}
}

func actionEvent(orgID, mode, mandateID string, typ outbox.Type, a JobAction, at time.Time, key string) (outbox.Event, error) {
	data, err := json.Marshal(map[string]JobAction{"action": a})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("storage: encode %s event: %w", typ, err)
	}
	return outbox.Event{OrgID: orgID, Mode: mode, MandateID: mandateID, Type: typ, Data: data, OccurredAt: at.UTC(), DedupeKey: key}, nil
}

// RecordActionMade tells a job's feed it made an action. operationID is the
// make operation, so a retried make announces once.
func (s *Store) RecordActionMade(ctx context.Context, orgID, mode, mandateID, operationID, name string, rev CapabilityRevision, at time.Time) error {
	ev, err := actionEvent(orgID, mode, mandateID, outbox.TypeActionMade, jobAction(name, rev), at, "action.made:"+operationID)
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, ev)
}

// UseTaskAction records that a job is running a revision of an action it
// has, and tells its feed when that revision differs from the one it ran
// last: the first run, or a newer implementation picked up since.
func (s *Store) UseTaskAction(ctx context.Context, orgID, mode, mandateID, taskID string, a TaskAction, at time.Time) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		prev, err := q.UsedTaskRevision(ctx, sqlcgen.UsedTaskRevisionParams{TaskID: taskID, CapabilityID: a.Revision.CapabilityID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: read used revision of %s: %w", a.Name, err)
		}
		if prev != nil && *prev == a.Revision.Revision {
			return nil
		}
		rev := a.Revision.Revision
		if err := q.SetUsedTaskRevision(ctx, sqlcgen.SetUsedTaskRevisionParams{TaskID: taskID, CapabilityID: a.Revision.CapabilityID, UsedRevision: &rev}); err != nil {
			return fmt.Errorf("storage: record used revision of %s: %w", a.Name, err)
		}
		ja := jobAction(a.Name, a.Revision)
		ja.PreviousRevision = prev
		ev, err := actionEvent(orgID, mode, mandateID, outbox.TypeActionUsed, ja, at,
			fmt.Sprintf("action.used:%s:%s:%d", taskID, a.Revision.CapabilityID, rev))
		if err != nil {
			return err
		}
		_, err = appendEvent(ctx, q, ev)
		return err
	})
}
