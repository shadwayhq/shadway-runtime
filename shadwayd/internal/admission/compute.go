package admission

import "context"

// Identity is the tenant and operation a model call is admitted under, carried on
// the context because modeldriver.Request has no field for it and the driver is
// deliberately dumb transport. The caller that knows the tenant (the worker driving
// a task) sets it; the admission decorator reads it.
//
// OperationID is the logical inference operation (per task, wake, attempt), and
// Attempt is the physical attempt index owned by the retry controller, never
// inferred in the driver: a DBOS replay of attempt N is idempotent, but a genuine
// retry (a 429 then a 500 then success) charges each attempt. Both are recorded in
// inference telemetry so provider retry amplification is measurable.
type Identity struct {
	OrgID       string
	Mode        string
	OperationID string
	Attempt     int
}

type identityKey struct{}

type internalKey struct{}

// WithIdentity attaches the tenant and operation identity a model call is admitted
// under. A call made without one is either an internal, non-tenant call (see
// WithInternalCall) or, on a production tenant path, a wiring bug the decorator can
// fail closed on.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// IdentityFrom returns the identity on the context, and false when none is set.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// WithInternalCall marks a model call as an internal, non-tenant one (a platform
// housekeeping inference, a test) that no tenant is billed or limited for, so the
// decorator admits it without an Identity rather than failing closed.
func WithInternalCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalKey{}, true)
}

// IsInternalCall reports whether the context was marked an internal call.
func IsInternalCall(ctx context.Context) bool {
	v, _ := ctx.Value(internalKey{}).(bool)
	return v
}
