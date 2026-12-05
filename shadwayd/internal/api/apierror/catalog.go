package apierror

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"

// row is the fixed consequence of a Code: the HTTP status it returns, the wire
// type class the contract groups it under, and whether retrying the same request
// unchanged could ever succeed.
type row struct {
	typ       gen.ErrorType
	status    int
	retryable bool
}

// catalog is the whole closed set of failures the API can return. Adding a
// failure mode is adding a row here — nowhere else decides a status or a type.
//
// retryable is true only where the same request, sent again unchanged, could
// succeed: the caller is being rate-limited, a prior request holding the
// idempotency lock is still finishing, or we failed transiently. A malformed
// request or a state conflict will fail again identically, so it is not
// retryable — retrying it only adds load.
var catalog = map[Code]row{
	CodeInvalidRequest:   {gen.ErrorTypeInvalidRequest, 400, false},
	CodeInvalidParameter: {gen.ErrorTypeInvalidRequest, 400, false},
	CodeMissingParameter: {gen.ErrorTypeInvalidRequest, 400, false},
	CodeLimitExceeded:    {gen.ErrorTypeInvalidRequest, 400, false},

	CodeAuthenticationRequired: {gen.ErrorTypeAuthenticationError, 401, false},
	CodeApiKeyRevoked:          {gen.ErrorTypeAuthenticationError, 401, false},

	CodeAccessRequired:         {gen.ErrorTypePermissionError, 403, false},
	CodeLivemodeMismatch:       {gen.ErrorTypePermissionError, 403, false},
	CodeAuthorityLimitExceeded: {gen.ErrorTypePermissionError, 403, false},

	CodeCapabilityNotEnabled:          {gen.ErrorTypePermissionError, 403, false},
	CodeCapabilityProviderUnavailable: {gen.ErrorTypeApiError, 503, false},
	CodeCapabilityCatalogUnavailable:  {gen.ErrorTypeApiError, 503, true},

	CodeResourceMissing: {gen.ErrorTypeNotFound, 404, false},
	CodePaymentRequired: {gen.ErrorTypePermissionError, 402, false},

	CodeIdempotencyKeyReused: {gen.ErrorTypeConflict, 409, false},
	CodeRequestInFlight:      {gen.ErrorTypeConflict, 409, true},
	CodeInvalidState:         {gen.ErrorTypeConflict, 409, false},
	CodeConflict:             {gen.ErrorTypeConflict, 409, false},
	// Not retryable: once the running reply finishes, the thread's revision
	// has moved, so the same request fails again as a conflict.
	CodeReplyInProgress: {gen.ErrorTypeConflict, 409, false},

	CodeModelUnsupported:      {gen.ErrorTypeInvalidRequest, 422, false},
	CodeCapabilityUnknown:     {gen.ErrorTypeInvalidRequest, 422, false},
	CodeCapabilityUnavailable: {gen.ErrorTypeInvalidRequest, 422, false},

	CodeRateLimited: {gen.ErrorTypeRateLimit, 429, true},

	CodeCapacityLimited:     {gen.ErrorTypeApiError, 503, true},
	CodeProviderRateLimited: {gen.ErrorTypeApiError, 503, true},

	CodeInternal:   {gen.ErrorTypeApiError, 500, true},
	CodeOverloaded: {gen.ErrorTypeApiError, 503, true},
}
