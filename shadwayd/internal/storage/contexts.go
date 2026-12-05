package storage

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

var _ agent.ContextRecorder = (*ContextRecorder)(nil)

// ContextRecorder implements agent.ContextRecorder over the compiled_contexts
// table: the verbatim prompt each wake was shown, kept so "why did it decide
// that" is answered from the record. Insert-once by the loop's deterministic
// id satisfies the port's idempotency contract across process restarts.
type ContextRecorder struct {
	store *Store
}

// NewContextRecorder builds a recorder over the store.
func NewContextRecorder(s *Store) *ContextRecorder {
	return &ContextRecorder{store: s}
}

// RecordContext inserts the compiled context once.
func (r *ContextRecorder) RecordContext(ctx context.Context, cc agent.CompiledContext) error {
	if cc.ID == "" {
		return fmt.Errorf("storage: record context: id is required")
	}
	trigger, err := json.Marshal(cc.Trigger)
	if err != nil {
		return fmt.Errorf("storage: marshal context trigger %s: %w", cc.ID, err)
	}
	prompt, err := json.Marshal(cc.Prompt)
	if err != nil {
		return fmt.Errorf("storage: marshal context prompt %s: %w", cc.ID, err)
	}
	// The compiled context is the verbatim prompt the model was shown this wake.
	// It must carry aliases only; a materialized value reaching it is a leak.
	if err := r.store.checkDurable(ctx, "compiled_context", prompt, trigger); err != nil {
		return err
	}
	if err := r.store.q.InsertCompiledContext(ctx, sqlcgen.InsertCompiledContextParams{
		ID:      cc.ID,
		TaskID:  cc.TaskID,
		Wake:    int32(cc.Wake),
		Trigger: trigger,
		Prompt:  prompt,
		At:      cc.At,
	}); err != nil {
		return fmt.Errorf("storage: record context %s: %w", cc.ID, err)
	}
	return nil
}

// ListCompiledContexts returns a task's recorded prompts in wake order.
func (s *Store) ListCompiledContexts(ctx context.Context, taskID string) ([]agent.CompiledContext, error) {
	rows, err := s.q.ListCompiledContextsByTask(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("storage: list contexts %s: %w", taskID, err)
	}
	return compiledContextsFromRows(rows)
}

// ListCompiledContextsByMandate returns every recorded prompt across a
// mandate's runs, in the order the loop saw them.
func (s *Store) ListCompiledContextsByMandate(ctx context.Context, mandateID string) ([]agent.CompiledContext, error) {
	rows, err := s.q.ListCompiledContextsByMandate(ctx, mandateID)
	if err != nil {
		return nil, fmt.Errorf("storage: list mandate contexts %s: %w", mandateID, err)
	}
	return compiledContextsFromRows(rows)
}

func compiledContextsFromRows(rows []sqlcgen.CompiledContext) ([]agent.CompiledContext, error) {
	out := make([]agent.CompiledContext, 0, len(rows))
	for _, row := range rows {
		cc := agent.CompiledContext{ID: row.ID, TaskID: row.TaskID, Wake: int(row.Wake), At: row.At}
		if err := json.Unmarshal(row.Trigger, &cc.Trigger); err != nil {
			return nil, fmt.Errorf("storage: unmarshal context trigger %s: %w", row.ID, err)
		}
		var prompt shadway.Prompt
		if err := json.Unmarshal(row.Prompt, &prompt); err != nil {
			return nil, fmt.Errorf("storage: unmarshal context prompt %s: %w", row.ID, err)
		}
		cc.Prompt = prompt
		out = append(out, cc)
	}
	return out, nil
}
