// Package apierror is the one place the service decides what a failure looks
// like on the wire. Every error the API returns is built here from a closed
// catalog, so its HTTP status, its machine-readable type, and whether a caller
// may retry are all decided together, once, and can never drift apart across
// handlers.
package apierror

import (
	"fmt"
	"time"
)

// Code is the stable, machine-readable name for one failure mode. It is the
// only thing a caller in the codebase chooses; the status, the wire type, and
// the retryable flag come with it from the catalog. That is the whole point of
// the type: you cannot return a 404 with a "conflict" type by accident, because
// you never write the status or the type — only the Code.
type Code string

const (
	// 400 — the request itself is wrong: malformed, or a field breaks a rule.
	CodeInvalidRequest   Code = "invalid_request"
	CodeInvalidParameter Code = "invalid_parameter"
	CodeMissingParameter Code = "missing_parameter"
	// CodeLimitExceeded is a request a workspace limit forbids. It is distinct
	// from invalid_parameter so a caller can tell a malformed request from one
	// an admin capped, and from authority_limit_exceeded, which is about the
	// caller's own mandate.
	CodeLimitExceeded Code = "limit_exceeded"

	// 401 — we do not know who is calling.
	CodeAuthenticationRequired Code = "authentication_required"
	CodeApiKeyRevoked          Code = "api_key_revoked"

	// 402 — new paid work requires an eligible billing account.
	CodePaymentRequired Code = "payment_required"

	// 403 — we know who is calling, but they may not do this.
	CodeAccessRequired       Code = "access_required"
	CodeLivemodeMismatch     Code = "livemode_mismatch"
	CodeCapabilityNotEnabled Code = "capability_not_enabled"

	// 403 — the caller asked for more than their mandate authorizes. This is a
	// ceiling on what was granted, not transient pressure, so retrying the same
	// request cannot succeed.
	CodeAuthorityLimitExceeded Code = "authority_limit_exceeded"

	// 404 — no such resource for this caller.
	CodeResourceMissing Code = "resource_missing"

	// 409 — the request clashes with current state or with an earlier request.
	CodeIdempotencyKeyReused Code = "idempotency_key_reused"
	CodeRequestInFlight      Code = "request_in_flight"
	CodeInvalidState         Code = "invalid_state"
	CodeConflict             Code = "conflict"
	// CodeReplyInProgress is a thread message sent while Shadway is still
	// answering the previous one. A thread runs one reply at a time; the
	// caller follows the running reply and sends once it finishes.
	CodeReplyInProgress Code = "reply_in_progress"

	// 422 — the request is well-formed but names something that cannot be used.
	CodeModelUnsupported      Code = "model_unsupported"
	CodeCapabilityUnknown     Code = "capability_unknown"
	CodeCapabilityUnavailable Code = "capability_unavailable"

	// 429 — the caller is sending too many requests.
	CodeRateLimited Code = "rate_limited"

	// 503 — a scarce resource is momentarily full, but the same request will
	// succeed once it drains, so both are retryable. capacity_limited is our own
	// concurrency or capacity ceiling; provider_rate_limited is an upstream vendor
	// throttling us. They are kept distinct so a caller (and our own metrics) can
	// tell a Shadway-side limit from a third-party one.
	CodeCapacityLimited     Code = "capacity_limited"
	CodeProviderRateLimited Code = "provider_rate_limited"

	// 500 / 503 — we failed, not the caller.
	CodeCapabilityProviderUnavailable Code = "capability_provider_unavailable"
	CodeCapabilityCatalogUnavailable  Code = "capability_catalog_unavailable"
	CodeInternal                      Code = "internal"
	CodeOverloaded                    Code = "overloaded"
)

// Error is one failure, ready to render. It names a catalog Code, carries a
// message safe to show the caller, an optional field path that was at fault, and
// an optional wrapped cause that we log but never send on the wire.
type Error struct {
	code       Code
	message    string
	param      string
	cause      error
	retryAfter time.Duration
}

// New builds an error for a catalog code with a caller-facing message. It panics
// if the code is not in the catalog — that can only be a typo in service code, a
// programming mistake we want to fail loudly on in the first test that hits it,
// never a runtime condition a caller can trigger.
func New(code Code, message string) *Error {
	if _, ok := catalog[code]; !ok {
		panic("apierror: unknown code " + string(code))
	}
	return &Error{code: code, message: message}
}

// WithParam names the request field that was at fault (e.g.
// "authority.spend.approval_threshold"). It returns the same error for chaining.
func (e *Error) WithParam(param string) *Error {
	e.param = param
	return e
}

// WithCause attaches the underlying error. It is written to the logs when the
// error is rendered but is never included in the response body — an internal
// cause must not leak to a caller.
func (e *Error) WithCause(cause error) *Error {
	e.cause = cause
	return e
}

// WithRetryAfter records how long the caller should wait before retrying. It is
// meaningful only on a retryable code; write renders it as the Retry-After header
// so a client backs off for a known window instead of guessing. A zero or
// negative duration is treated as "unknown" and emits no header.
func (e *Error) WithRetryAfter(d time.Duration) *Error {
	e.retryAfter = d
	return e
}

// Code returns the error's catalog code.
func (e *Error) Code() Code { return e.code }

// Error makes *Error an error. The string is for logs, not for callers; the
// wire body comes from the catalog and the fields, not from this text.
func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.code, e.message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.code, e.message)
}

// Unwrap exposes the wrapped cause to errors.Is and errors.As.
func (e *Error) Unwrap() error { return e.cause }

// Internal wraps an unexpected failure as a generic 500. The caller sees only a
// fixed, safe message; the real cause rides along for the logs.
func Internal(cause error) *Error {
	return New(CodeInternal, "An unexpected error occurred.").WithCause(cause)
}
