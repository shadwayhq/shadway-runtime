package agent

import (
	"context"

	"github.com/shadwayhq/shadway-runtime"
)

// The verifier is the last check before a high-consequence action executes: an
// adversarial model pass whose only job is to find a reason the action should
// NOT go out. It runs after the gateway has allowed (or paused) the action and
// after the deterministic sufficiency and numeric checks pass — so it sees only
// actions that are already authorized and already grounded, and its job is the
// judgment those cannot make: does the drafted action actually follow from its
// evidence, or does it overreach?
//
// It narrows only. It can turn an Allow into a block (deny) or an escalate
// (pause); it can never widen a denial into an allow. An error from the verifier
// is treated as a block: a check that could not run is not a check that passed.
//
// The verdict type ([shadway.Verification]) lives in the core package because
// the ledger persists it and cannot import agent. The port and its input stay
// here, where the assertions and requirements it judges against are defined.

// VerifierInput is everything the verifier judges an action against: the action
// itself, what it is required to satisfy, and the grounded basis and evidence it
// cited. The verifier never sees credentials and cannot execute anything.
type VerifierInput struct {
	OperationID  string // stable identity of this verification attempt
	Task         Task
	Action       shadway.Action
	Requirements ExecutionRequirements
	Basis        []Assertion
	Evidence     []shadway.EvidenceRef
}

// Verifier is the adversarial action check. It is an OPTIONAL port: a nil
// Verifier means a required verification cannot run, and the requirements layer
// treats that as fail-closed (an action that requires verification it cannot get
// does not execute). Wiring one adds a step and ships with the resolver deploy.
type Verifier interface {
	Verify(ctx context.Context, in VerifierInput) (shadway.Verification, error)
}
