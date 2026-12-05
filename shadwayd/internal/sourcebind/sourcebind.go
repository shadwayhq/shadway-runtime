// Package sourcebind is the registry that turns a source instance record
// into a live adapter. It is the retriever's SourceResolver: the retrieval
// gateway has already allowed the request when this runs, so resolving here
// is wiring, never authorization.
//
// Vendor-backed kinds (public_web, gmail) register a factory when their
// vendor is configured. A kind with no factory resolves to an error, and the
// retriever records the request as failed.
package sourcebind

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/humansource"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Factory builds the adapter for one instance. credentialRef is the task's
// binding for the instance, empty for built-ins; scope is the artifact scope
// the retrieval runs in, which per-mandate sources (uploads) need.
type Factory func(ctx context.Context, inst source.Instance, credentialRef string, scope artifact.Scope) (source.EvidenceSource, error)

// ErrNoAdapter: no factory is registered for the instance's kind.
var ErrNoAdapter = errors.New("sourcebind: no adapter for source kind")

// Registry maps source kinds to factories.
type Registry struct {
	mu        sync.RWMutex
	factories map[source.Kind]Factory
}

// New builds a registry with the upload source registered.
func New(db *storage.Store) *Registry {
	r := &Registry{factories: make(map[source.Kind]Factory)}
	r.Register(source.KindHuman, func(_ context.Context, inst source.Instance, _ string, scope artifact.Scope) (source.EvidenceSource, error) {
		return humansource.New(db, inst.ID, scope.OrgID, scope.Mode, scope.MandateID), nil
	})
	return r
}

// Register binds a kind to a factory, replacing any earlier one.
func (r *Registry) Register(kind source.Kind, f Factory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factories[kind] = f
}

// Source builds the adapter for an instance.
func (r *Registry) Source(ctx context.Context, inst source.Instance, credentialRef string, scope artifact.Scope) (source.EvidenceSource, error) {
	r.mu.RLock()
	f, ok := r.factories[inst.Kind]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoAdapter, inst.Kind)
	}
	return f(ctx, inst, credentialRef, scope)
}
