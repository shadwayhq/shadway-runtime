package service

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ModelSource backs the verifier's lookup of which model verifies a task's
// actions. Today that is the task's own pinned agent model — the same model that
// plans is the one that adversarially checks its own drafts, which is enough to
// catch overreach the planner is blind to because it wrote it. A dedicated
// verifier model is a later choice this seam already isolates: the verifier asks
// for a model by task, never by name.
type ModelSource struct {
	store *storage.Store
}

// NewModelSource builds the verifier's model source over a store.
func NewModelSource(store *storage.Store) *ModelSource {
	return &ModelSource{store: store}
}

// ModelFor returns the provider-qualified model id pinned for the task. It
// satisfies verifier.ModelSource structurally, so the service does not depend on
// the verifier package.
func (s *ModelSource) ModelFor(ctx context.Context, taskID string) (string, error) {
	return s.store.TaskModel(ctx, taskID)
}
