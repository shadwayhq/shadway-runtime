package runtimeadapt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// SourceCatalog is the runtime's agent.SourceCatalog: it lists the source
// instances a task may retrieve from, read from the task's signed mandate. The
// mandate's Sources ARE the authority — the model never names a source outside
// them — so the catalog returns exactly the granted instances the control plane
// still has, in the mandate's own order.
//
// It reads the granted set from the signed document rather than from a task
// join table because there is none: a mandate's source grants live only in the
// signed authority, resolved instance-by-instance the same way the loader wires
// their credentials. An instance the catalog no longer has is skipped, not an
// error — the router simply cannot route to it, and the retrieval gateway would
// deny it at use anyway.
type SourceCatalog struct{ db *storage.Store }

var _ agent.SourceCatalog = (*SourceCatalog)(nil)

// NewSourceCatalog binds the catalog to the store the rest of the runtime loads
// from, so a task only ever sees its own mandate's granted instances.
func NewSourceCatalog(db *storage.Store) *SourceCatalog { return &SourceCatalog{db: db} }

// Instances implements agent.SourceCatalog. It runs inside a DBOS step, so the
// order is deterministic: it follows the signed mandate's Sources, and each
// instance is loaded by id under the task's tenant scope.
func (c *SourceCatalog) Instances(ctx context.Context, taskID string) ([]source.Instance, error) {
	tm, err := c.db.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var m shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &m); err != nil {
		return nil, fmt.Errorf("runtimeadapt: unmarshal signed mandate for task %s: %w", taskID, err)
	}
	if len(m.Sources) == 0 {
		return nil, nil
	}
	out := make([]source.Instance, 0, len(m.Sources))
	for _, g := range m.Sources {
		inst, err := c.db.GetSourceInstance(ctx, g.SourceInstanceID, tm.OrgID, tm.Mode)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			continue
		case err != nil:
			return nil, fmt.Errorf("runtimeadapt: load source instance %s for task %s: %w", g.SourceInstanceID, taskID, err)
		}
		out = append(out, inst.Instance)
	}
	return out, nil
}
