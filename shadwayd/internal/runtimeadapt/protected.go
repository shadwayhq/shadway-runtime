package runtimeadapt

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// ProtectedDisclosureBroker is the resolver's port onto the disclosure broker. It
// resolves the task-scoped alias a model passed into a protected param to the
// value it names, and authorizes disclosing that value to a proposed sink. The
// hosted adapter (protectedbind) wraps the isolated broker and store, so the
// resolver never imports the protected plane. Nil leaves the protected path off:
// a deployment with no protected-data plane treats a protected param exactly as it
// did before the plane existed.
type ProtectedDisclosureBroker interface {
	// ResolveAlias returns the value the task-scoped alias names. ok is false when
	// the task holds no such alias, which the resolver treats as a rejection: the
	// model referenced a protected value it was never shown.
	ResolveAlias(ctx context.Context, taskID, alias string) (ResolvedAlias, bool, error)
	// Authorize decides whether the proposed disclosure may happen and, when it may,
	// returns the immutable authorization and the canonical destination that becomes
	// the value's sole reader. It never returns a value.
	Authorize(ctx context.Context, intent protecteddata.DisclosureIntent, actorID string) (DisclosureDecision, error)
}

// ResolvedAlias is the value a task-scoped alias names: the id the broker governs
// and the kind the resolver checks against the param's declared kind. It carries
// no value.
type ResolvedAlias struct {
	ValueID string
	Kind    protecteddata.Kind
}

// DisclosureOutcome is the broker's verdict on a proposed disclosure.
type DisclosureOutcome int

const (
	// DisclosureDenied means policy forbids the disclosure outright.
	DisclosureDenied DisclosureOutcome = iota + 1
	// DisclosureNeedsApproval means no standing consent covers it; a human must
	// decide before it can happen.
	DisclosureNeedsApproval
	// DisclosureAuthorized means a consent rule permits it; the value may be
	// materialized at execution time.
	DisclosureAuthorized
)

// DisclosureDecision is the broker's answer to one Authorize call. AuthorizationID
// AuthorizationID is meaningful only when authorized. Destination is meaningful
// for authorized and needs-approval outcomes: it is the broker-canonical address
// that becomes the disclosed param's only reader.
type DisclosureDecision struct {
	Outcome         DisclosureOutcome
	AuthorizationID string
	Destination     string
	Reason          string
}
