package operation

import (
	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// LeaseToken returns the lease token the Handle is fenced by, for a driver
// that journals its own state in the same fenced transactions as the
// runtime's (see storage.OpFence).
func (h *Handle) LeaseToken() string { return h.token }

// HandleDeps are the collaborators of a Handle built outside the runner.
type HandleDeps struct {
	Store       *storage.Store
	Guard       TaskGuard
	EffectGuard *Guard
	Admission   *admission.Controller
	Clock       shadway.Clock
}

// NewHandle builds a fenced Handle over an operation the caller already
// leased with token. The runner builds its own; this exists for a driver's
// integration tests, which lease and drive operations step by step to prove
// takeover behavior, and for tools that act on one leased operation.
func NewHandle(d HandleDeps, token string, op storage.Operation) *Handle {
	return &Handle{
		store: d.Store, guard: d.Guard, effectGuard: d.EffectGuard, admission: d.Admission,
		clock: d.Clock, token: token, op: op,
	}
}
