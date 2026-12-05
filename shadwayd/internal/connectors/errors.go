package connectors

import (
	"errors"
	"fmt"
)

// Code is the closed set of connector failure codes. A recipe node branches
// on these, never on a vendor's message.
type Code string

// The closed error set. unknown_outcome means a write may have landed; the
// caller verifies instead of retrying.
const (
	CodeBadInput       Code = "bad_input"
	CodeNotFound       Code = "not_found"
	CodeRejected       Code = "rejected"
	CodeUnavailable    Code = "unavailable"
	CodeUnknownOutcome Code = "unknown_outcome"
)

// Codes lists every code in the closed set, in documentation order.
var Codes = []Code{CodeBadInput, CodeNotFound, CodeRejected, CodeUnavailable, CodeUnknownOutcome}

// Valid reports whether c is in the closed set.
func (c Code) Valid() bool {
	switch c {
	case CodeBadInput, CodeNotFound, CodeRejected, CodeUnavailable, CodeUnknownOutcome:
		return true
	}
	return false
}

// Error is a connector failure. Message is plain language that is safe to
// show a person and to record; it never contains credential material or the
// vendor's raw response. Err keeps the underlying cause for logs.
type Error struct {
	Code    Code
	Message string
	// Retryable marks a failure that did not dispatch the effect and may be
	// tried again later as the same operation, such as a rate limit.
	Retryable bool
	Err       error
}

// Error renders the code and the safe message only. The wrapped cause is
// reachable through Unwrap for logs, never through the string.
func (e *Error) Error() string {
	if e.Message == "" {
		return "connector: " + string(e.Code)
	}
	return "connector: " + string(e.Code) + ": " + e.Message
}

// Unwrap returns the underlying cause.
func (e *Error) Unwrap() error { return e.Err }

// Errorf builds an Error with a formatted safe message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Wrap builds an Error around cause with a safe message.
func Wrap(code Code, cause error, message string) *Error {
	return &Error{Code: code, Message: message, Err: cause}
}

// CodeOf returns the closed code carried by err. An error that is not a
// connector Error is reported as unavailable: the connector failed before it
// could say more, and nothing was dispatched as far as the caller can tell.
// A nil error has no code.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) && e.Code.Valid() {
		return e.Code
	}
	return CodeUnavailable
}

// MessageOf returns the safe message carried by err, or a generic sentence
// for its code. Callers use it wherever a failure is shown or recorded, so a
// vendor's own error text never leaves the connector.
func MessageOf(err error) string {
	var e *Error
	if errors.As(err, &e) && e.Message != "" {
		return e.Message
	}
	switch CodeOf(err) {
	case CodeBadInput:
		return "The request was not valid for this app."
	case CodeNotFound:
		return "The record was not found."
	case CodeRejected:
		return "The app refused the request."
	case CodeUnknownOutcome:
		return "The app did not confirm whether the change was made."
	case "":
		return ""
	}
	return "The app is unavailable right now."
}
