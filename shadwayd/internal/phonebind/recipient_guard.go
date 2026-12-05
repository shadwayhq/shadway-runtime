package phonebind

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
)

func (a *callStore) AuthorizePhoneDispatch(ctx context.Context, taskID, destination string) (bool, error) {
	orgID, _, _, err := a.scope(ctx, taskID)
	if err != nil {
		return false, err
	}
	return recipients.NewDispatchGuard(a.store).Phone(ctx, orgID, destination)
}

var _ phone.DispatchAuthorizer = (*callStore)(nil)
