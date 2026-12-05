package apierror

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// docsBase is prepended to a code to form the docs_url in every error. Callers
// can open the returned link and read exactly what the code means.
const docsBase = "https://docs.shadway.com/errors/"

// Write renders err as the contract's error envelope and sends it. It is the
// single exit for a failure returned from a handler: the strict server's
// response-error hook points here. An error that is not one of ours is treated
// as an internal fault — the caller gets a generic 500 and the real cause goes
// only to the logs.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	write(w, r, coerce(err, CodeInternal))
}

// WriteRequestError renders err for a failure raised while reading the request —
// parameter binding and body decoding, before any handler ran. Anything not
// already one of ours is treated as a malformed request (400), never a 500,
// because the request never got far enough to be the server's fault.
func WriteRequestError(w http.ResponseWriter, r *http.Request, err error) {
	write(w, r, coerce(err, CodeInvalidRequest))
}

// write serializes a resolved Error into the wire envelope. The status and type
// come from the catalog, the request id from the context, so the shape is
// identical no matter which failure raised it.
func write(w http.ResponseWriter, r *http.Request, e *Error) {
	// An internal fault sends the caller a generic message, so its real cause must
	// reach the logs or it is lost — the comment on Write long claimed this
	// happened, but nothing did it. Log it here, the single exit, with the request
	// id so a 500 can be traced back to what actually failed. Handled exactly once.
	if e.code == CodeInternal && e.cause != nil {
		slog.ErrorContext(r.Context(), "request failed with an internal error",
			"request_id", reqctx.RequestID(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"cause", e.cause,
		)
	}

	c := catalog[e.code]

	var param *string
	if e.param != "" {
		param = &e.param
	}

	body := gen.ErrorResponse{
		Error: gen.APIError{
			Type:      c.typ,
			Code:      string(e.code),
			Message:   e.message,
			Param:     param,
			RequestId: reqctx.RequestID(r.Context()),
			DocsUrl:   docsBase + string(e.code),
			Retryable: c.retryable,
		},
	}

	payload, marshalErr := json.Marshal(body)
	if marshalErr != nil {
		// This envelope is a fixed, always-serializable shape, so this branch is
		// unreachable in practice. If it ever fires we still owe the caller a
		// clean close with a real status, not a half-written body.
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	// Retry-After is advisory backoff, not part of the JSON envelope: a client can
	// honor it without parsing the body. Only emit it when we actually know the
	// window and the code is one a caller may retry, and round up so we never tell
	// a caller to retry before the resource has really freed.
	if e.retryAfter > 0 && c.retryable {
		secs := int64(math.Ceil(e.retryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(c.status)
	_, _ = w.Write(payload)
}

// coerce turns any error into a catalog Error. One of ours passes through
// unchanged. A parameter-binding or body-decoding error from the generated
// server becomes a specific 400. Everything else falls back to the caller's
// chosen default, keeping the original as the logged cause.
func coerce(err error, fallback Code) *Error {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr
	}
	if pe, ok := paramError(err); ok {
		return pe
	}
	return New(fallback, fallbackMessage(fallback)).WithCause(err)
}

func fallbackMessage(fallback Code) string {
	if fallback == CodeInvalidRequest {
		return "The request could not be processed."
	}
	return "An unexpected error occurred."
}

// paramError recognizes the typed errors the generated server raises when a
// path, query, or header parameter is missing or malformed, and the standard
// JSON decode errors from a bad request body, and maps each to a precise 400
// that names the offending parameter. A recognized error also carries which
// field to point the caller at.
func paramError(err error) (*Error, bool) {
	switch e := err.(type) {
	case *gen.RequiredParamError:
		return New(CodeMissingParameter, fmt.Sprintf("Missing required parameter: %s.", e.ParamName)).WithParam(e.ParamName), true
	case *gen.RequiredHeaderError:
		return New(CodeMissingParameter, fmt.Sprintf("Missing required header: %s.", e.ParamName)).WithParam(e.ParamName), true
	case *gen.InvalidParamFormatError:
		return New(CodeInvalidParameter, fmt.Sprintf("Invalid value for parameter %s.", e.ParamName)).WithParam(e.ParamName), true
	case *gen.TooManyValuesForParamError:
		return New(CodeInvalidParameter, fmt.Sprintf("Parameter %s was provided more than once.", e.ParamName)).WithParam(e.ParamName), true
	case *gen.UnmarshalingParamError:
		return New(CodeInvalidParameter, fmt.Sprintf("Could not read parameter %s.", e.ParamName)).WithParam(e.ParamName), true
	case *gen.UnescapedCookieParamError:
		return New(CodeInvalidParameter, fmt.Sprintf("Invalid cookie parameter %s.", e.ParamName)).WithParam(e.ParamName), true
	}

	// The generated server wraps a bad JSON body as an ordinary error; the cause
	// underneath is a standard library decode error. Match on that so malformed
	// JSON is a clean 400 rather than being mistaken for an internal fault.
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return New(CodeInvalidRequest, "Request body is not valid JSON."), true
	}

	return nil, false
}
