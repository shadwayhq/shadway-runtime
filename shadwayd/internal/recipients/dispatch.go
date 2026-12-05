package recipients

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type DispatchStore interface {
	GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error)
	RecipientPermitted(context.Context, string, string, string) (bool, error)
}

type DispatchGuard struct{ store DispatchStore }

func NewDispatchGuard(store DispatchStore) *DispatchGuard { return &DispatchGuard{store: store} }

// Email checks final explicit provider recipients. Implicit thread addressing,
// CC/BCC and multiple recipients are unavailable for enrolled v1 plans.
//
// An organization with no plan fails closed: admission activates one, and
// the operator backfill covers workspaces admitted before it did, so a
// planless organization is a gap to fix, not a grandfathered permission.
func (g *DispatchGuard) Email(ctx context.Context, orgID string, to, cc, bcc []string) (bool, error) {
	plan, err := g.store.GetPlanEntitlement(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(to) != 1 || len(cc) != 0 || len(bcc) != 0 {
		return false, nil
	}
	destination, err := CanonicalDestination("email", to[0])
	if err != nil {
		return false, nil
	}
	if plan.Plan != billingplan.Sandbox {
		return true, nil
	}
	return g.store.RecipientPermitted(ctx, orgID, "email", destination)
}

// Phone checks a final call or message destination. Like Email, it fails
// closed for an organization with no plan.
func (g *DispatchGuard) Phone(ctx context.Context, orgID, destination string) (bool, error) {
	plan, err := g.store.GetPlanEntitlement(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	canonical, err := CanonicalDestination("phone", destination)
	if err != nil {
		return false, nil
	}
	if plan.Plan != billingplan.Sandbox {
		return true, nil
	}
	return g.store.RecipientPermitted(ctx, orgID, "phone", canonical)
}
