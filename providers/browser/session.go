package browser

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steel"
)

// Sessions is the browser-compute port: an ephemeral vendor session the
// runtime's run loop drives. The retry contract is per method and load-bearing:
//
//   - Get, Screenshot, Release are retry-safe reads/idempotent stops.
//   - Act is at-most-once: the caller claims a durable step row before
//     dispatch and NEVER re-dispatches a claimed step; an ambiguous outcome
//     ([IsIndeterminate]) is settled by re-observation, not by retrying.
//   - Start is at-most-once: the vendor documents no create idempotency, so an
//     ambiguous outcome ([IsStartUnknown]) must not be re-POSTed. The caller
//     chose the session id, so it MAY probe Get once with that id and adopt a
//     create that actually landed; an inconclusive probe settles the run
//     indeterminate, and the orphaned session dies at its configured timeout.
type Sessions interface {
	Start(ctx context.Context, spec StartSpec) (SessionState, error)
	Get(ctx context.Context, sessionID string) (SessionState, error)
	Screenshot(ctx context.Context, sessionID string) (Screenshot, error)
	// DOMSnapshot reads a fresh DOM/accessibility snapshot of the live page.
	// Retry-safe read. A vendor without the surface fails with an error
	// [IsDOMUnavailable] classifies; the caller must block DOM-gated features
	// on any error rather than fall back to pixel evidence.
	DOMSnapshot(ctx context.Context, sessionID string) (DOMSnapshot, error)
	Act(ctx context.Context, sessionID string, act Act) error
	// ProtectedFill is the execution-only sink for a broker-materialized value.
	// The caller must focus the intended field first. Keeping this separate from
	// Act makes it impossible to persist the plaintext in an Act or expose it to
	// the browser reasoner's ordinary type tool.
	ProtectedFill(ctx context.Context, sessionID string, value protecteddata.Plaintext) error
	Release(ctx context.Context, sessionID string) error
}

// IsStartUnknown reports whether err leaves a Start's effect unknown: the
// create may have produced a live, billable session whose identity the caller
// never received. Never call Start again for the same run.
func IsStartUnknown(err error) bool {
	return steel.IsIndeterminate(err)
}

// IsDOMUnavailable reports whether err means the vendor cannot serve a DOM
// snapshot at all — the endpoint or the session is definitively absent, not
// transiently failing. Every DOMSnapshot error blocks a DOM-gated feature;
// this one says the vendor will never serve it for this session.
func IsDOMUnavailable(err error) bool {
	return steel.IsDOMUnavailable(err)
}

// IsIndeterminate reports whether err leaves an Act's effect unknown (a
// timeout or ambiguous upstream failure) — the claimed step settles
// indeterminate and the next observation reconciles it.
func IsIndeterminate(err error) bool {
	return steel.IsIndeterminate(err)
}

// IsSessionGone reports whether err means the session no longer exists at the
// vendor — definitively, not ambiguously.
func IsSessionGone(err error) bool {
	return steel.Status(err) == 404
}
