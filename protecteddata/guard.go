package protecteddata

import "context"

// Guard is the leak boundary. Every durable or textual sink calls it before it
// persists, and the model driver calls it around every request and completion.
// It exists to catch a plaintext that reached a surface it must never reach.
//
// It is defense in depth and test tooling, not the primary guarantee. The real
// guarantee is structural: a [Plaintext] never enters a prompt, an action's
// params, durable state, a result, or a model request in the first place, so
// there is nothing for the guard to find. The guard is the backstop that turns a
// structural mistake into a loud failure instead of a silent leak.
//
// This package defines only the interface. The concrete guard, with its
// fingerprint registry and shape patterns, lives in the hosted protectedstore
// package next to the broker that mints the plaintext it fingerprints.
type Guard interface {
	// CheckDurable scans bytes about to be written to a durable surface (a ledger
	// row, a state blob, a compiled context, an event, an approval, a
	// notification, a browser step). It returns an error if the bytes carry a
	// known plaintext or match a protected-value shape. The caller must abort the
	// write on error and persist nothing. surface names the sink for diagnostics.
	CheckDurable(ctx context.Context, surface string, payload []byte) error

	// CheckModelRequest scans the text of an outbound model request (system
	// prompt and messages) before it is sent. It returns an error if any
	// protected plaintext is present, so a leak never reaches a vendor.
	CheckModelRequest(ctx context.Context, texts []string) error

	// CheckModelCompletion scans the text of a model completion (message text,
	// reasoning, and tool-call arguments) before any of it becomes durable or a
	// proposed action. A compromised page can make the model echo a value it was
	// shown; this stops that echo from persisting or driving an effect.
	CheckModelCompletion(ctx context.Context, texts []string) error
}

// NopGuard returns a Guard that admits everything. A durable sink or a model
// driver holds a Guard unconditionally so it never needs a nil check; where no
// protected store is configured, that Guard is this one. It lives here, in the
// interface package, so a sink can default to it without importing the hosted
// protectedstore package that holds the real guard.
func NopGuard() Guard { return nopGuard{} }

type nopGuard struct{}

func (nopGuard) CheckDurable(context.Context, string, []byte) error   { return nil }
func (nopGuard) CheckModelRequest(context.Context, []string) error    { return nil }
func (nopGuard) CheckModelCompletion(context.Context, []string) error { return nil }
