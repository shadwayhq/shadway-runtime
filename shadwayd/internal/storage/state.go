package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// TaskRow is the durable execution record for one run of a mandate. It is
// separate from the mandate itself, which is the durable unit of responsibility.
type TaskRow struct {
	TaskID        string
	MandateID     string
	OrgID         string
	Mode          string
	Run           int32
	RuntimeStatus string
}

// CreateTask inserts (or updates) the execution row for a run. task_id is the
// DBOS workflow id; the caller sets it (the mandate id for run 1, mandate_id +
// "/r" + n for a resume).
func (s *Store) CreateTask(ctx context.Context, t TaskRow) error {
	state, err := json.Marshal(agent.State{})
	if err != nil {
		return fmt.Errorf("storage: marshal empty state: %w", err)
	}
	if err := s.q.UpsertTask(ctx, sqlcgen.UpsertTaskParams{
		TaskID:        t.TaskID,
		MandateID:     t.MandateID,
		OrgID:         t.OrgID,
		Mode:          t.Mode,
		Run:           t.Run,
		State:         state,
		RuntimeStatus: t.RuntimeStatus,
	}); err != nil {
		return fmt.Errorf("storage: create task %s: %w", t.TaskID, err)
	}
	return nil
}

// TaskControl is the out-of-band command state the runtime's Controller reads at
// the top of a wake.
type TaskControl struct {
	Status         string
	PauseRequested bool
	BillingBlocked bool
}

// GetTaskControl returns a task's pause/cancel command state, read from its
// mandate. A canceled mandate has status "canceled".
func (s *Store) GetTaskControl(ctx context.Context, taskID string) (TaskControl, error) {
	row, err := s.q.GetTaskControl(ctx, taskID)
	if err != nil {
		return TaskControl{}, fmt.Errorf("storage: task control %s: %w", taskID, err)
	}
	return TaskControl{Status: row.Status, PauseRequested: row.PauseRequested, BillingBlocked: row.BillingBlocked}, nil
}

// TaskRef is a task's identity and tenant scope, enough to key an event or a
// status projection back to its mandate.
type TaskRef struct {
	MandateID string
	OrgID     string
	Mode      string
}

// TaskRef returns a task's mandate id and tenant scope.
func (s *Store) TaskRef(ctx context.Context, taskID string) (TaskRef, error) {
	row, err := s.q.GetTask(ctx, taskID)
	if err != nil {
		return TaskRef{}, fmt.Errorf("storage: task ref %s: %w", taskID, err)
	}
	return TaskRef{MandateID: row.MandateID, OrgID: row.OrgID, Mode: row.Mode}, nil
}

// CapabilityTool is one capability the task may propose, in the shape the planner
// renders into a model tool: the fully-namespaced action name, a description, and
// the input JSON Schema, all read from the pinned capability revision.
type CapabilityTool struct {
	Name        string
	Description string
	InputSchema []byte
	Effect      shadway.ActionEffect

	// The action's pinned consequence floor, read by the ActionResolver to
	// assess and stamp each action's consequence. Consequence is the
	// ConsequenceLevel string (empty when the effect alone decides); Impacts name
	// what the action touches when wrong; MaterialAmountMinor is the spend at or
	// above which its money movement is material.
	Consequence         shadway.ConsequenceLevel
	Impacts             []string
	MaterialAmountMinor int64

	// Execution is operation for a published recipe action: calling it places
	// a durable firing rather than returning its final result.
	Execution shadway.ExecutionMode

	// Via names the capability a call to this tool runs as, when it is not
	// the tool's own name: an action the job found runs as actions.run with
	// the tool's name and inputs as its params, so the job's one grant covers
	// every action it finds.
	Via string
}

// FoundActionsVia is the capability found actions run as.
const FoundActionsVia = "actions.run"

// ToolProvider lists the app tools a task may use.
type ToolProvider func(ctx context.Context, taskID string) ([]CapabilityTool, error)

// SetToolProvider installs the app tools every task tool list includes. It
// is called once at boot, before any task runs.
func (s *Store) SetToolProvider(p ToolProvider) { s.appTools = p }

// appendNew appends the tools whose names the list does not have yet.
func appendNew(tools []CapabilityTool, more ...CapabilityTool) []CapabilityTool {
	for _, t := range more {
		if !slices.ContainsFunc(tools, func(have CapabilityTool) bool { return have.Name == t.Name }) {
			tools = append(tools, t)
		}
	}
	return tools
}

// TaskModel returns the qualified model id the task plans against, from the agent
// revision the mandate pinned.
func (s *Store) TaskModel(ctx context.Context, taskID string) (string, error) {
	model, err := s.q.GetTaskModel(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: task model %s: %w", taskID, err)
	}
	return model, nil
}

// TaskAgentCapabilityConfig returns the task's agent id and the per-capability
// configuration its mandate pinned (the agent revision's copy, never the
// mutable head) — what the browser runner resolves its reasoning model from.
func (s *Store) TaskAgentCapabilityConfig(ctx context.Context, taskID string) (agentID string, config []byte, err error) {
	row, err := s.q.GetTaskAgentCapabilityConfig(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, fmt.Errorf("storage: task capability config %s: %w", taskID, err)
	}
	return row.AgentID, row.CapabilityConfig, nil
}

// TaskCapabilityTools returns the capability tools a task may propose, from its
// pinned capability revisions.
func (s *Store) TaskCapabilityTools(ctx context.Context, taskID string) ([]CapabilityTool, error) {
	rows, err := s.q.GetTaskCapabilityTools(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("storage: task tools %s: %w", taskID, err)
	}
	tools := make([]CapabilityTool, len(rows))
	for i, r := range rows {
		tools[i] = CapabilityTool{
			Name: r.Name, Description: r.Description, InputSchema: r.InputSchema,
			Effect:      shadway.ActionEffect(r.Effect),
			Consequence: shadway.ConsequenceLevel(r.Consequence),
			Impacts:     r.Impacts, MaterialAmountMinor: r.MaterialAmountMinor,
		}
		if r.RunsAsOperation {
			tools[i].Execution = shadway.ExecutionOperation
		}
	}
	// The actions the job found, each at the implementation of its contract
	// it runs now. A name the mandate pinned keeps the pinned tool.
	found, err := s.TaskActions(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if s.appTools != nil {
		apps, err := s.appTools(ctx, taskID)
		if err != nil {
			return nil, err
		}
		tools = appendNew(tools, apps...)
	}
	for _, a := range found {
		if slices.ContainsFunc(tools, func(t CapabilityTool) bool { return t.Name == a.Name }) {
			continue
		}
		r := a.Revision
		tools = append(tools, CapabilityTool{
			Name: a.Name, Description: r.Description, InputSchema: r.InputSchema,
			Effect: shadway.ActionEffect(r.Effect), Consequence: shadway.ConsequenceLevel(r.Consequence),
			Impacts: r.Impacts, MaterialAmountMinor: r.MaterialAmountMinor,
			Execution: shadway.ExecutionOperation, Via: FoundActionsVia,
		})
	}
	return tools, nil
}

// LoadState reads a task's replay checkpoint. A task that has never been saved
// reads back as the zero State (the runtime rebuilds the rest by replay). This
// is the state half of the runtime's agent.Store.
func (s *Store) LoadState(ctx context.Context, taskID string) (agent.State, error) {
	raw, err := s.q.GetTaskState(ctx, taskID)
	if err != nil {
		return agent.State{}, fmt.Errorf("storage: load state %s: %w", taskID, err)
	}
	if len(raw) == 0 {
		return agent.State{}, nil
	}
	var st agent.State
	if err := json.Unmarshal(raw, &st); err != nil {
		return agent.State{}, fmt.Errorf("storage: unmarshal state %s: %w", taskID, err)
	}
	return st, nil
}

// SaveState writes a task's replay checkpoint. It is a replacement upsert keyed
// by taskID; repeating the same call does not create a second write.
func (s *Store) SaveState(ctx context.Context, taskID string, st agent.State) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("storage: marshal state %s: %w", taskID, err)
	}
	if err := s.checkDurable(ctx, "agent_state", raw); err != nil {
		return err
	}
	summary := agent.SummarizePlan(st)
	items, err := json.Marshal(summary.Items)
	if err != nil {
		return fmt.Errorf("storage: marshal plan summary %s: %w", taskID, err)
	}
	// The plan's projection commits with the checkpoint, so a page never shows
	// progress the job could lose on replay.
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.SaveTaskState(ctx, sqlcgen.SaveTaskStateParams{TaskID: taskID, State: raw}); err != nil {
			return fmt.Errorf("storage: save state %s: %w", taskID, err)
		}
		if summary.Total == 0 {
			return nil
		}
		if err := q.SaveJobProgress(ctx, sqlcgen.SaveJobProgressParams{
			TaskID: taskID, ItemsTotal: int32(summary.Total), ItemsDone: int32(summary.Done), ItemsBlocked: int32(summary.Blocked),
			ActiveTitle: strPtrOrNil(summary.Active), BlockedReason: strPtrOrNil(summary.BlockedReason),
			Items: items, Digest: summary.Digest,
		}); err != nil {
			return fmt.Errorf("storage: save job progress %s: %w", taskID, err)
		}
		return nil
	})
}

// JobProgress is a job's plan as a person sees it, kept beside its
// checkpoint (see SaveState).
type JobProgress struct {
	MandateID     string
	Total         int
	Done          int
	Blocked       int
	Active        string
	BlockedReason string
	Items         []agent.PlanSummaryItem
	UpdatedAt     time.Time
}

// GetJobProgress reads a job's progress. A job that has not planned yet has
// none, and reads as ErrNotFound.
func (s *Store) GetJobProgress(ctx context.Context, orgID, mode, mandateID string) (JobProgress, error) {
	row, err := s.q.GetJobProgress(ctx, sqlcgen.GetJobProgressParams{MandateID: mandateID, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return JobProgress{}, ErrNotFound
	}
	if err != nil {
		return JobProgress{}, fmt.Errorf("storage: get job progress %s: %w", mandateID, err)
	}
	p := JobProgress{
		MandateID: row.MandateID, Total: int(row.ItemsTotal), Done: int(row.ItemsDone), Blocked: int(row.ItemsBlocked),
		UpdatedAt: row.UpdatedAt,
	}
	if row.ActiveTitle != nil {
		p.Active = *row.ActiveTitle
	}
	if row.BlockedReason != nil {
		p.BlockedReason = *row.BlockedReason
	}
	if err := json.Unmarshal(row.Items, &p.Items); err != nil {
		return JobProgress{}, fmt.Errorf("storage: decode job progress %s: %w", mandateID, err)
	}
	return p, nil
}
