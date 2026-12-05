package recipebind

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
)

// ConnectionResolver opens a connection's credentials for one step. The
// driver calls it only after the step is authorized: for a write, after the
// effect guard allowed the effect; for a read, after the firing's mandate was
// checked runnable. The Connection it returns is used for the one call and
// never persisted, logged, or shown to a model.
type ConnectionResolver interface {
	Open(ctx context.Context, req ConnectionRequest) (recipe.Connection, error)
}

// ConnectionRequest names the connection a step needs. Connection is the id a
// step pinned; empty means the workspace's connection for that app.
type ConnectionRequest struct {
	OrgID       string
	Mode        string
	ConnectorID string
	Connection  string
}

// ChildRequest is the browser job a Use-a-website step starts, limited to
// the step's own authority, which is never more than the firing holds.
type ChildRequest struct {
	ParentOperationID string
	TaskID            string
	MandateID         string
	OrgID             string
	Mode              string
	Node              string
	// Key identifies the child for idempotency: a retried launch of the same
	// step finds the child it already started.
	Key string
	// Objective is the evaluated goal and StartURL where the job begins.
	Objective string
	StartURL  string
	// Fields are the values the child is asked to report back.
	Fields []recipe.Field
}

// ChildStatus is where a child job stands.
type ChildStatus struct {
	Done    bool
	Code    recipe.Code
	Summary string
	Outputs map[string]any
}

// ChildLauncher starts and checks a child job. Launch is idempotent on
// ChildRequest.Key and returns the child's reference.
type ChildLauncher interface {
	Launch(ctx context.Context, req ChildRequest) (string, error)
	Status(ctx context.Context, ref string) (ChildStatus, error)
}
