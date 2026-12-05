package threads

import "context"

// Apps lists the apps a workspace has connected and a job may use. It is
// satisfied by an adapter over the connections service, which owns the
// connector registry and every credential; threads only see ids and names.
type Apps interface {
	// Connected lists the apps with an active connection whose connector
	// can run, coming-soon ones excluded.
	Connected(ctx context.Context, orgID, mode string) ([]ConnectedApp, error)
	// Connectable lists the apps the workspace could connect and has not,
	// so a draft can name one the person connects before Start.
	Connectable(ctx context.Context, orgID, mode string) ([]ConnectedApp, error)
}
