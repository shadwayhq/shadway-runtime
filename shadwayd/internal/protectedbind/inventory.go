// Package protectedbind binds the isolated protected-data store to the runtime
// ports that need it, the same way browserbind and phonebind bind their
// providers. It is one of the few packages allowed to import protectedstore: it
// keeps that dependency out of the agent loop, the planner, and the compiler,
// which see only the neutral agent-level ports this package satisfies.
package protectedbind

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// scopeLoader resolves a task to its tenant scope. *storage.Store satisfies it.
type scopeLoader interface {
	LoadMandateForTask(ctx context.Context, taskID string) (storage.TaskMandate, error)
}

// inventorySource is the slice of the protected store the inventory adapter uses:
// find the principal's subjects and mint their task-scoped aliases.
// *protectedstore.Store satisfies it.
type inventorySource interface {
	SubjectsForActor(ctx context.Context, orgID, actorID string) ([]protectedstore.Subject, error)
	MintAliases(ctx context.Context, orgID, mode, taskID string, subjectIDs []string) ([]protectedstore.AliasRef, error)
}

// Inventory adapts the protected store to agent.ProtectedInventory. It resolves a
// task's tenant scope, finds the values its principal holds, mints a stable
// task-scoped alias for each, and returns the masked view the compiler renders. It
// discloses nothing: every ref carries a handle and metadata, never a value.
type Inventory struct {
	scope scopeLoader
	store inventorySource
}

var _ agent.ProtectedInventory = (*Inventory)(nil)

// NewInventory binds the runtime's task scope loader and the protected store into
// the inventory port.
func NewInventory(scope scopeLoader, store inventorySource) *Inventory {
	return &Inventory{scope: scope, store: store}
}

// Inventory returns the masked handles the task's principal may name. A task whose
// principal holds no protected values gets an empty inventory, not an error: most
// tasks touch no protected data, and that is not a failure.
func (i *Inventory) Inventory(ctx context.Context, taskID, principalID string) ([]agent.ProtectedRef, error) {
	scope, err := i.scope.LoadMandateForTask(ctx, taskID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("protectedbind: task scope: %w", err)
	}

	subjects, err := i.store.SubjectsForActor(ctx, scope.OrgID, principalID)
	if err != nil {
		return nil, fmt.Errorf("protectedbind: subjects for principal: %w", err)
	}
	if len(subjects) == 0 {
		return nil, nil
	}
	subjectIDs := make([]string, 0, len(subjects))
	for _, s := range subjects {
		subjectIDs = append(subjectIDs, s.ID)
	}

	refs, err := i.store.MintAliases(ctx, scope.OrgID, scope.Mode, taskID, subjectIDs)
	if err != nil {
		return nil, fmt.Errorf("protectedbind: mint aliases: %w", err)
	}

	out := make([]agent.ProtectedRef, 0, len(refs))
	for _, r := range refs {
		out = append(out, agent.ProtectedRef{
			Alias:      r.Alias,
			Kind:       string(r.Kind),
			Exposure:   string(r.Exposure),
			VerifiedAt: r.VerifiedAt,
		})
	}
	return out, nil
}
