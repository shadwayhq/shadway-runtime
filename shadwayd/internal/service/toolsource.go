package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/planner"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// ToolSource backs the planner's per-wake lookup of a task's model and capability
// tools from the mandate's pins. It is what makes a running mandate plan against the
// tools and model it was created with, not whatever the catalog holds today: both
// come from the revisions the mandate pinned, resolved by the task id the context
// compiler stamps into each prompt.
type ToolSource struct {
	store *storage.Store
}

var _ planner.ToolSource = (*ToolSource)(nil)

// NewToolSource builds the planner's tool source over a store.
func NewToolSource(store *storage.Store) *ToolSource {
	return &ToolSource{store: store}
}

// ToolsFor implements planner.ToolSource.
func (s *ToolSource) ToolsFor(ctx context.Context, prompt shadway.Prompt) (string, []modeldriver.Tool, error) {
	taskID := prompt.Meta[planner.MetaTaskID]
	if taskID == "" {
		return "", nil, fmt.Errorf("service: prompt carries no task id; the context compiler must stamp %q", planner.MetaTaskID)
	}

	model, err := s.store.TaskModel(ctx, taskID)
	if err != nil {
		return "", nil, err
	}
	rows, err := s.store.TaskCapabilityTools(ctx, taskID)
	if err != nil {
		return "", nil, err
	}

	tools := make([]modeldriver.Tool, len(rows))
	for i, r := range rows {
		schema := json.RawMessage(r.InputSchema)
		if len(schema) == 0 {
			// A capability with no declared input still needs a well-formed schema so
			// the model tool validates; an empty object accepts no parameters.
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tools[i] = modeldriver.Tool{Name: r.Name, Description: r.Description, InputSchema: schema}
	}
	return model, tools, nil
}
