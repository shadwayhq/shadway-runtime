package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// NewMandate is the create-time input for one mandate. It carries the pins that
// make a run reproducible, the objective and soft guidance, both authority forms
// (the public projection and the signed runtime document), and the mandate.created
// event to append in the same transaction — so the mandate, its authority, its
// first run, and its birth event all commit together or not at all.
type NewMandate struct {
	MandateID             string
	OrgID                 string
	Mode                  string
	AgentID               string
	AgentRevisionID       string
	CapabilityRevisionIDs []string
	PlannerRevision       string
	Objective             string
	Guidance              []string
	Deadline              *time.Time
	ExpiresAt             *time.Time
	CreatedBy             string
	Metadata              []byte

	// InitialState is the first run's agent state. Empty means a fresh state;
	// a runtime-started job sets it to start the run on the event behind it.
	InitialState []byte

	// Authority is the public authority projection (jsonb); SignedDocument is the
	// signed runtime mandate re-verified on read. Both are version 1.
	Authority      []byte
	SignedDocument []byte

	// Created is the mandate.created event; its Data is the public payload the
	// service already shaped. Its sequence and id are assigned inside the write.
	Created outbox.Event
}

// CreateMandate writes a mandate and everything that must exist with it in one
// transaction: the mandate head, its version-1 authority, the first run's task
// (task_id == mandate id), and the mandate.created event. Grants are not stored —
// they are wiring the runtime rebuilds from the signed mandate's capabilities at
// load time, not authority — so nothing here pins a credential.
func (s *Store) CreateMandate(ctx context.Context, n NewMandate) error {
	capRevs := n.CapabilityRevisionIDs
	if capRevs == nil {
		capRevs = []string{}
	}
	guidance := n.Guidance
	if guidance == nil {
		guidance = []string{}
	}
	metadata := n.Metadata
	if len(metadata) == 0 {
		metadata = []byte(`{}`)
	}

	initialState := n.InitialState
	if len(initialState) == 0 {
		empty, err := json.Marshal(agent.State{})
		if err != nil {
			return fmt.Errorf("storage: marshal empty state: %w", err)
		}
		initialState = empty
	}

	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := checkPlanCreation(ctx, q, n); err != nil {
			return err
		}
		if err := q.InsertMandate(ctx, sqlcgen.InsertMandateParams{
			ID: n.MandateID, OrgID: n.OrgID, Mode: n.Mode, AgentID: n.AgentID,
			AgentRevisionID: n.AgentRevisionID, CapabilityRevisionIds: capRevs,
			PlannerRevision: n.PlannerRevision, Objective: n.Objective, Guidance: guidance,
			Deadline: n.Deadline, ExpiresAt: n.ExpiresAt, CreatedBy: n.CreatedBy, Metadata: metadata,
		}); err != nil {
			if isUniqueViolation(err, "mandates_pkey") {
				return ErrAlreadyExists
			}
			return fmt.Errorf("storage: insert mandate %s: %w", n.MandateID, err)
		}
		if err := q.InsertAuthorityVersion(ctx, sqlcgen.InsertAuthorityVersionParams{
			MandateID: n.MandateID, Version: 1, OrgID: n.OrgID, Mode: n.Mode,
			Authority: n.Authority, SignedDocument: n.SignedDocument, CreatedBy: n.CreatedBy,
		}); err != nil {
			return fmt.Errorf("storage: insert authority v1 for %s: %w", n.MandateID, err)
		}
		// The first run's task id is the mandate id (see the tasks schema).
		if err := q.UpsertTask(ctx, sqlcgen.UpsertTaskParams{
			TaskID: n.MandateID, MandateID: n.MandateID, OrgID: n.OrgID, Mode: n.Mode,
			Run: 1, State: initialState, RuntimeStatus: "running",
		}); err != nil {
			return fmt.Errorf("storage: insert task for %s: %w", n.MandateID, err)
		}
		if _, err := appendEvent(ctx, q, n.Created); err != nil {
			return fmt.Errorf("storage: append created event for %s: %w", n.MandateID, err)
		}
		return nil
	})
}

// TaskMandate is what the runtime's Store port needs to rebuild one run: the tenant
// scope, the objective (the task goal), the agent name (the task family), and the
// signed runtime mandate to re-verify before the gateway trusts it.
type TaskMandate struct {
	MandateID      string
	OrgID          string
	Mode           string
	Objective      string
	AgentID        string
	AgentName      string
	SignedDocument []byte
	// CreatedBy is the actor who created the mandate: the person who started
	// the job. Resources a person owns (their inbox) are chosen by it.
	CreatedBy string
	// ConfigVersion and Guidance are the job's current configuration: the
	// person's instructions, which change while the job runs when they steer
	// it. Not authority; the signed document is.
	ConfigVersion int32
	Guidance      []string
}

// LoadMandateForTask returns the signed authority and scope for a task's current
// run. The runtime adapter re-verifies the signed document and assembles the
// agent.Task from it — this layer returns bytes, not trust.
func (s *Store) LoadMandateForTask(ctx context.Context, taskID string) (TaskMandate, error) {
	row, err := s.q.LoadMandateForTask(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TaskMandate{}, ErrNotFound
	}
	if err != nil {
		return TaskMandate{}, fmt.Errorf("storage: load mandate for task %s: %w", taskID, err)
	}
	return TaskMandate{
		MandateID: row.MandateID, OrgID: row.OrgID, Mode: row.Mode,
		Objective: row.Objective, AgentID: row.AgentID, AgentName: row.AgentName,
		SignedDocument: row.SignedDocument, CreatedBy: row.CreatedBy,
		ConfigVersion: row.ConfigVersion, Guidance: row.Guidance,
	}, nil
}

// ListCreatedMandateTaskIDs returns committed first-run workflow identities that
// are still awaiting their first durable transition. A caller may safely submit
// every returned id to DBOS again because the workflow id is the task id.
func (s *Store) ListCreatedMandateTaskIDs(ctx context.Context, limit int32) ([]string, error) {
	ids, err := s.q.ListCreatedMandateTaskIDs(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list created mandate tasks: %w", err)
	}
	return ids, nil
}

// Mandate is the service's read view of one mandate's head.
type Mandate struct {
	ID                    string
	OrgID                 string
	Mode                  string
	AgentID               string
	AgentName             string
	AgentRevisionID       string
	CapabilityRevisionIDs []string
	Objective             string
	Status                string
	PauseKind             *string
	CurrentSummary        string
	WaitingOn             *string
	CurrentApprovalID     *string
	AuthorityVersion      int32
	ConfigVersion         int32
	Deadline              *time.Time
	ExpiresAt             *time.Time
	CreatedBy             string
	Guidance              []string
	Metadata              []byte
	CreatedAt             time.Time
	UpdatedAt             time.Time

	// Authority is the public authority projection of the current version, carried
	// inline by the read queries so a projection has the whole wire shape in hand.
	Authority []byte
}

// MandateRun identifies one durable execution episode of a mandate. It is used
// by resume recovery to restart the exact task already prepared after an
// ambiguous scheduler failure rather than allocating a duplicate run.
type MandateRun struct {
	TaskID string
	Run    int32
}

// GetMandate reads one mandate's head within an org and mode.
func (s *Store) GetMandate(ctx context.Context, id, orgID, mode string) (Mandate, error) {
	row, err := s.q.GetMandate(ctx, sqlcgen.GetMandateParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Mandate{}, ErrNotFound
	}
	if err != nil {
		return Mandate{}, fmt.Errorf("storage: get mandate %s: %w", id, err)
	}
	return mandateFromGetRow(row), nil
}

// LatestMandateRun returns the newest task prepared for a mandate.
func (s *Store) LatestMandateRun(ctx context.Context, mandateID string) (MandateRun, error) {
	row, err := s.q.LatestMandateTask(ctx, mandateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return MandateRun{}, ErrNotFound
	}
	if err != nil {
		return MandateRun{}, fmt.Errorf("storage: latest run for %s: %w", mandateID, err)
	}
	return MandateRun{TaskID: row.TaskID, Run: row.Run}, nil
}

// GetMandateAuthority returns the public authority projection for one version.
func (s *Store) GetMandateAuthority(ctx context.Context, mandateID string, version int32) ([]byte, error) {
	raw, err := s.q.GetMandateAuthority(ctx, sqlcgen.GetMandateAuthorityParams{MandateID: mandateID, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get authority %s v%d: %w", mandateID, version, err)
	}
	return raw, nil
}

// MandateFilter narrows a workspace mandate listing. A nil/empty field is no
// filter on that dimension, so any combination composes.
type MandateFilter struct {
	Statuses []string // mandate statuses to include; empty means all
	Agent    string   // one agent id; empty means all agents
}

// ListMandates returns up to limit mandates for an org and mode, newest first,
// narrowed by the filter and resuming strictly after the (afterCreated, afterID)
// cursor when set.
func (s *Store) ListMandates(ctx context.Context, orgID, mode string, filter MandateFilter, limit int32, afterCreated *time.Time, afterID *string) ([]Mandate, error) {
	rows, err := s.q.ListMandates(ctx, sqlcgen.ListMandatesParams{
		OrgID: orgID, Mode: mode, Statuses: filter.Statuses, Agent: strPtr(filter.Agent),
		Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list mandates for %s/%s: %w", orgID, mode, err)
	}
	out := make([]Mandate, len(rows))
	for i, row := range rows {
		out[i] = mandateFromListRow(row)
	}
	return out, nil
}

// StatusUpdate is a projected status change for a mandate's head, written by the
// command and runtime paths (never a client). Summary and WaitingOn refresh the
// public "what is it doing" view alongside the status.
type StatusUpdate struct {
	Status    string
	Summary   string
	WaitingOn string
}

// MandateCommand is the persistence input shared by lifecycle commands. Named
// fields keep tenant scope, compare-and-set state, timestamps, and event payloads
// explicit at every call site.
type MandateCommand struct {
	MandateID        string
	OrgID            string
	Mode             string
	ExpectedStatus   string
	Summary          string
	At               time.Time
	Event            outbox.Event
	ApprovalEventFor ApprovalEventFactory
}

// RequestMandatePause records a manual pause request when the mandate still has
// the status the service validated. It returns false when a concurrent lifecycle
// command moved the mandate first. The status itself does not change here: the
// running task projects paused only after it reaches its next durable boundary.
func (s *Store) RequestMandatePause(ctx context.Context, command MandateCommand) (bool, error) {
	rows, err := s.q.RequestMandatePause(ctx, sqlcgen.RequestMandatePauseParams{
		ID: command.MandateID, OrgID: command.OrgID, Mode: command.Mode,
		ExpectedStatus: command.ExpectedStatus, Summary: command.Summary, At: command.At,
	})
	if err != nil {
		return false, fmt.Errorf("storage: request pause for %s: %w", command.MandateID, err)
	}
	return rows == 1, nil
}

// CancelMandate moves a mandate directly to canceled and appends its public
// status event in the same transaction. It returns false when expectedStatus no
// longer matches because another command won the race.
func (s *Store) CancelMandate(ctx context.Context, command MandateCommand) (bool, error) {
	applied := false
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		seq, err := q.MoveMandateByCommand(ctx, sqlcgen.MoveMandateByCommandParams{
			ID: command.MandateID, OrgID: command.OrgID, Mode: command.Mode,
			ExpectedStatus: command.ExpectedStatus, NextStatus: "canceled",
			Summary: command.Summary, At: command.At,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: cancel mandate %s: %w", command.MandateID, err)
		}
		if err := cancelPendingApprovals(ctx, q, command); err != nil {
			return err
		}
		command.Event.DedupeKey = fmt.Sprintf("mandate.status_changed:%s:%d", command.MandateID, seq)
		if _, err := appendEvent(ctx, q, command.Event); err != nil {
			return fmt.Errorf("storage: append cancel event for %s: %w", command.MandateID, err)
		}
		applied = true
		return nil
	})
	return applied, err
}

// ResumeMandate prepares a fresh execution run and appends the paused-to-created
// status event atomically. The new task inherits the previous run's checkpoint so
// a manual pause does not erase accumulated context. Starting the DBOS workflow is
// a separate post-commit operation performed by the service.
func (s *Store) ResumeMandate(ctx context.Context, command MandateCommand) (string, bool, error) {
	var taskID string
	applied := false
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		seq, err := q.MoveMandateByCommand(ctx, sqlcgen.MoveMandateByCommandParams{
			ID: command.MandateID, OrgID: command.OrgID, Mode: command.Mode,
			ExpectedStatus: command.ExpectedStatus, NextStatus: "created",
			Summary: command.Summary, At: command.At,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: prepare resume for %s: %w", command.MandateID, err)
		}
		if err := cancelPendingApprovals(ctx, q, command); err != nil {
			return err
		}

		latest, err := q.LatestMandateTask(ctx, command.MandateID)
		if err != nil {
			return fmt.Errorf("storage: load resume checkpoint for %s: %w", command.MandateID, err)
		}
		run, err := q.NextMandateRun(ctx, command.MandateID)
		if err != nil {
			return fmt.Errorf("storage: allocate resume run for %s: %w", command.MandateID, err)
		}
		taskID = fmt.Sprintf("%s/r%d", command.MandateID, run)
		if err := q.UpsertTask(ctx, sqlcgen.UpsertTaskParams{
			TaskID: taskID, MandateID: command.MandateID, OrgID: command.OrgID, Mode: command.Mode,
			Run: run, State: latest.State, RuntimeStatus: "running",
		}); err != nil {
			return fmt.Errorf("storage: create resumed task %s: %w", taskID, err)
		}

		command.Event.DedupeKey = fmt.Sprintf("mandate.status_changed:%s:%d", command.MandateID, seq)
		if _, err := appendEvent(ctx, q, command.Event); err != nil {
			return fmt.Errorf("storage: append resume event for %s: %w", command.MandateID, err)
		}
		applied = true
		return nil
	})
	return taskID, applied, err
}

func cancelPendingApprovals(
	ctx context.Context,
	q *sqlcgen.Queries,
	command MandateCommand,
) error {
	rows, err := q.CancelPendingMandateApprovals(ctx, sqlcgen.CancelPendingMandateApprovalsParams{
		MandateID: command.MandateID,
		UpdatedAt: command.At,
	})
	if err != nil {
		return fmt.Errorf("storage: cancel approvals for mandate %s: %w", command.MandateID, err)
	}
	if len(rows) == 0 {
		return nil
	}
	if command.ApprovalEventFor == nil {
		return errors.New("storage: approval event factory is required to cancel pending approvals")
	}
	for _, row := range rows {
		approval := approvalFromRow(row)
		event, err := command.ApprovalEventFor(approval)
		if err != nil {
			return fmt.Errorf("storage: shape canceled approval event %s: %w", approval.ID, err)
		}
		event.OrgID = approval.OrgID
		event.Mode = approval.Mode
		event.MandateID = approval.MandateID
		event.DedupeKey = "approval.resolved:" + approval.ID
		if _, err := appendEvent(ctx, q, event); err != nil {
			return fmt.Errorf("storage: append canceled approval event %s: %w", approval.ID, err)
		}
	}
	return nil
}

// UpdateMandateStatus writes a projected status change. It is the store half of the
// status matrix: the runtime adapter derives the public status from a wake event
// and calls this in the same breath it appends the mandate.status_changed event.
func (s *Store) UpdateMandateStatus(ctx context.Context, mandateID string, u StatusUpdate) error {
	if err := s.q.UpdateMandateStatus(ctx, sqlcgen.UpdateMandateStatusParams{
		ID: mandateID, Status: u.Status, CurrentSummary: u.Summary, WaitingOn: strPtr(u.WaitingOn),
	}); err != nil {
		return fmt.Errorf("storage: update status for %s: %w", mandateID, err)
	}
	return nil
}

// ProjectMandateStatus writes a status change and its mandate.status_changed
// event in one transaction, so the head's status and the public event that
// announces it can never disagree. It is the store call the runtime's WakeObserver
// makes when it derives a new public status from a wake.
//
// The store — not the caller — assigns the event's dedupe key, because only the
// store holds the monotonic that makes the key both unique per transition and
// stable under the runtime's at-least-once step retries: the per-mandate status
// change ordinal the same UPDATE bumps. The caller supplies everything else,
// including the payload it already shaped.
//
// A mandate that is already terminal moves no further: the UPDATE matches no row,
// so no ordinal is returned and no event is appended, and the call is a no-op. This
// is what lets a late finish event (a wake that resolves after a cancel already
// landed) fall through harmlessly instead of resurrecting a closed mandate.
func (s *Store) ProjectMandateStatus(ctx context.Context, mandateID string, u StatusUpdate, ev outbox.Event) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		seq, err := q.MoveMandateStatus(ctx, sqlcgen.MoveMandateStatusParams{
			ID: mandateID, Status: u.Status, Summary: u.Summary, WaitingOn: strPtr(u.WaitingOn),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already terminal; nothing to move and nothing to announce
		}
		if err != nil {
			return fmt.Errorf("storage: project status for %s: %w", mandateID, err)
		}
		// Keyed by the event's own type: the same change ordinal announces a
		// status move or a progress note, and the key must say which.
		ev.DedupeKey = fmt.Sprintf("%s:%s:%d", ev.Type, mandateID, seq)
		if _, err := appendEvent(ctx, q, ev); err != nil {
			return fmt.Errorf("storage: append status event for %s: %w", mandateID, err)
		}
		return nil
	})
}

func mandateFromGetRow(row sqlcgen.GetMandateRow) Mandate {
	return Mandate{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, AgentID: row.AgentID, AgentName: row.AgentName,
		AgentRevisionID: row.AgentRevisionID, CapabilityRevisionIDs: row.CapabilityRevisionIds,
		Objective: row.Objective, Status: row.Status, PauseKind: row.PauseKind,
		CurrentSummary: row.CurrentSummary, WaitingOn: row.WaitingOn, CurrentApprovalID: row.CurrentApprovalID,
		AuthorityVersion: row.AuthorityVersion, ConfigVersion: row.ConfigVersion, Deadline: row.Deadline, ExpiresAt: row.ExpiresAt,
		CreatedBy: row.CreatedBy, Guidance: row.Guidance, Metadata: row.Metadata,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Authority: row.Authority,
	}
}

func mandateFromListRow(row sqlcgen.ListMandatesRow) Mandate {
	return Mandate{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, AgentID: row.AgentID, AgentName: row.AgentName,
		AgentRevisionID: row.AgentRevisionID, CapabilityRevisionIDs: row.CapabilityRevisionIds,
		Objective: row.Objective, Status: row.Status, PauseKind: row.PauseKind,
		CurrentSummary: row.CurrentSummary, WaitingOn: row.WaitingOn, CurrentApprovalID: row.CurrentApprovalID,
		AuthorityVersion: row.AuthorityVersion, ConfigVersion: row.ConfigVersion, Deadline: row.Deadline, ExpiresAt: row.ExpiresAt,
		CreatedBy: row.CreatedBy, Guidance: row.Guidance, Metadata: row.Metadata,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Authority: row.Authority,
	}
}

// TaskAuthorityHead is the small, always-fresh part of a task's authority: which
// immutable signed configuration currently binds it, whether it was paused or
// canceled, and the spend already committed and reserved under it. Guards read
// it on every check and look the signed document up by (MandateID,
// ConfigVersion), so a cache of verified documents never outlives a change of
// authority.
type TaskAuthorityHead struct {
	MandateID      string
	ConfigVersion  int32
	Status         string
	PauseRequested bool
	CommittedMinor int64
	ReservedMinor  int64
}

// GetTaskAuthorityHead reads a task's authority head, or ErrNotFound.
func (s *Store) GetTaskAuthorityHead(ctx context.Context, taskID string) (TaskAuthorityHead, error) {
	row, err := s.q.GetTaskAuthorityHead(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TaskAuthorityHead{}, ErrNotFound
	}
	if err != nil {
		return TaskAuthorityHead{}, fmt.Errorf("storage: task authority head %s: %w", taskID, err)
	}
	return TaskAuthorityHead{
		MandateID: row.MandateID, ConfigVersion: row.ConfigVersion,
		Status: row.Status, PauseRequested: row.PauseRequested,
		CommittedMinor: row.CommittedMinor, ReservedMinor: row.ReservedMinor,
	}, nil
}

// GetMandateConfigDocument loads the signed document of one configuration
// version, or ErrNotFound. Versions are append-only, so the bytes returned for a
// given (mandateID, version) never change.
func (s *Store) GetMandateConfigDocument(ctx context.Context, mandateID string, version int32) ([]byte, error) {
	doc, err := s.q.GetMandateConfigDocument(ctx, sqlcgen.GetMandateConfigDocumentParams{MandateID: mandateID, Version: version})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: mandate config document %s v%d: %w", mandateID, version, err)
	}
	return doc, nil
}
