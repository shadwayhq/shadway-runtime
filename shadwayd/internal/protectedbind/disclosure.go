package protectedbind

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
)

// aliasResolver and disclosureAuthorizer are the two halves of the protected store
// the disclosure adapter uses. *protectedstore.Store resolves an alias to a value;
// *protectedstore.Broker authorizes disclosing it. Splitting them keeps the seam
// narrow and lets a test drive the resolver with fakes.
type aliasResolver interface {
	ResolveAlias(ctx context.Context, taskID, alias string) (protectedstore.ValueMeta, error)
}

type disclosureAuthorizer interface {
	Authorize(ctx context.Context, intent protecteddata.DisclosureIntent, actorID string) (protectedstore.Decision, error)
	Materialize(ctx context.Context, authorizationID string) (protecteddata.Plaintext, error)
	MarkDelivered(ctx context.Context, authorizationID string) error
	MarkUnknown(ctx context.Context, authorizationID string) error
}

func (d *Disclosure) Materialize(ctx context.Context, authorizationID string) (protecteddata.Plaintext, error) {
	return d.broker.Materialize(ctx, authorizationID)
}

func (d *Disclosure) MarkDelivered(ctx context.Context, authorizationID string) error {
	return d.broker.MarkDelivered(ctx, authorizationID)
}

func (d *Disclosure) MarkUnknown(ctx context.Context, authorizationID string) error {
	return d.broker.MarkUnknown(ctx, authorizationID)
}

// Disclosure binds the isolated broker and store to the resolver's disclosure
// port, so the action resolver can authorize a protected param without importing
// the protected plane.
type Disclosure struct {
	store  aliasResolver
	broker disclosureAuthorizer
}

var _ runtimeadapt.ProtectedDisclosureBroker = (*Disclosure)(nil)

// NewDisclosure binds the store's alias resolution and the broker's authorization
// into one port for the action resolver.
func NewDisclosure(store aliasResolver, broker disclosureAuthorizer) *Disclosure {
	return &Disclosure{store: store, broker: broker}
}

// ResolveAlias returns the value a task-scoped alias names, or ok=false when the
// task holds no such alias. A missing alias is a normal rejection (the model named
// a value it does not hold), not an infrastructure error.
func (d *Disclosure) ResolveAlias(ctx context.Context, taskID, alias string) (runtimeadapt.ResolvedAlias, bool, error) {
	meta, err := d.store.ResolveAlias(ctx, taskID, alias)
	if errors.Is(err, pgx.ErrNoRows) {
		return runtimeadapt.ResolvedAlias{}, false, nil
	}
	if err != nil {
		return runtimeadapt.ResolvedAlias{}, false, err
	}
	return runtimeadapt.ResolvedAlias{ValueID: meta.ID, Kind: meta.Kind}, true, nil
}

// Authorize maps the broker's decision onto the resolver's neutral outcome. The
// authorization id and canonical destination are read only when the disclosure was
// authorized; a needs-approval decision carries no authorization yet.
func (d *Disclosure) Authorize(
	ctx context.Context,
	intent protecteddata.DisclosureIntent,
	actorID string,
) (runtimeadapt.DisclosureDecision, error) {
	decision, err := d.broker.Authorize(ctx, intent, actorID)
	if err != nil {
		return runtimeadapt.DisclosureDecision{}, err
	}
	out := runtimeadapt.DisclosureDecision{Reason: decision.Reason, Destination: decision.Destination}
	switch decision.Outcome {
	case protectedstore.OutcomeAuthorized:
		out.Outcome = runtimeadapt.DisclosureAuthorized
		out.AuthorizationID = decision.Authorization.ID
		out.Destination = decision.Authorization.Intent.Destination
	case protectedstore.OutcomeNeedsApproval:
		out.Outcome = runtimeadapt.DisclosureNeedsApproval
	default:
		out.Outcome = runtimeadapt.DisclosureDenied
	}
	return out, nil
}
