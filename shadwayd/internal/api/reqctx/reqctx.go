// Package reqctx carries per-request values through the context: what the
// middleware sets early in the chain and everything after it — handlers, the
// error writer, the request logger — reads back.
//
// The keys live here, in a package that imports nothing else of ours, so the
// middleware that writes a value and the code that reads it can both depend on
// this package without depending on each other. That is what keeps the error
// writer (which needs the request id) from having to import the middleware
// (which needs the error writer).
package reqctx

import "context"

type contextKey int

const (
	requestIDKey contextKey = iota
	principalKey
	apiVersionKey
)

// Principal is who a request is acting as, established by the auth middleware
// from the presented API key. Everything downstream scopes its work to this: the
// organization owns the data, the mode fixes whether reads and writes touch live
// or test data, and the actor is who the audit trail names for anything the
// request does.
type Principal struct {
	OrgID          string // the organization the key belongs to
	Mode           string // "live" or "test", fixed by the key
	APIKeyID       string // the key that authenticated the request
	CredentialID   string // API key or federated session used for admission limits
	HumanUserID    string
	BillingAdmin   bool
	RecipientAdmin bool
	// OrgAdmin is a person with the workspace admin role. API keys carry no
	// person and are not gated by it.
	OrgAdmin bool
	// Builder and Publisher are a person's permissions to edit custom
	// actions and automations and to publish them. API keys carry no person
	// and are not gated by them.
	Builder   bool
	Publisher bool
	// ModeOverride is set when a signed-in builder asked for test mode with
	// the Shadway-Mode header; sessions are otherwise live.
	ModeOverride bool
	ActorID      string // the machine actor that acts on the key's behalf
}

// WithPrincipal returns a context carrying the authenticated principal. The auth
// middleware sets it once the key checks out.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey, p)
}

// PrincipalFrom returns the authenticated principal and whether one is present.
// It is absent only before the auth middleware has run or on an unauthenticated
// path; a handler behind auth can rely on ok being true.
func PrincipalFrom(ctx context.Context) (p Principal, ok bool) {
	p, ok = ctx.Value(principalKey).(Principal)
	return p, ok
}

func WithAPIVersion(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, apiVersionKey, version)
}

func APIVersion(ctx context.Context) string {
	version, _ := ctx.Value(apiVersionKey).(string)
	return version
}

// WithRequestID returns a context carrying the request's opaque id. The
// request-id middleware sets it once, at the very top of the chain.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// RequestID returns the request's opaque id, or "" if the request-id middleware
// has not run yet. The error writer stamps it into every error so a caller can
// quote one id and we can find the exact request in the logs.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}
