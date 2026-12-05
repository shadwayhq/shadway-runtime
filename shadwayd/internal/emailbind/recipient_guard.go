package emailbind

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/providers/email"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
)

func (a *sendStore) AuthorizeEmailDispatch(ctx context.Context, taskID string, to, cc, bcc []string) (bool, error) {
	orgID, _, err := a.scope(ctx, taskID)
	if err != nil {
		return false, err
	}
	return recipients.NewDispatchGuard(a.store).Email(ctx, orgID, to, cc, bcc)
}

var _ email.DispatchAuthorizer = (*sendStore)(nil)
