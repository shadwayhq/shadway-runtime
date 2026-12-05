package recipe

import (
	"context"
	"errors"
	"fmt"
)

// This file is the recipe runtime's view of the connector framework. The
// framework itself (shadwayd/internal/connectors) owns the real port; these
// declarations mirror its names (Registry, Connector, Manifest, Connection,
// Scope, Catalog, Request, Response, Observation, and the closed error Code
// set), and recipebind's adapter maps one onto the other. Tests use a fake
// Registry.

// Registry looks up connectors by id ("google_sheets", "microsoft_excel").
type Registry interface {
	Get(id string) (Connector, bool)
	// List includes coming-soon entries.
	List() []Manifest
}

// Connector is one connected system's adapter.
type Connector interface {
	Manifest() Manifest
	// Metadata lists objects and fields for a connection (builder pickers,
	// validation, and the nightly drift check).
	Metadata(ctx context.Context, conn Connection, scope Scope) (Catalog, error)
	// Do performs one node operation. Exactly-once is the caller's fence; Do
	// honors req.IdempotencyKey per the manifest's idempotency strategy.
	Do(ctx context.Context, conn Connection, req Request) (Response, error)
	// Verify reads back the result of a prior write for a Verify node.
	Verify(ctx context.Context, conn Connection, req Request, prior Response) (Observation, error)
}

// Manifest status values.
const (
	StatusAvailable  = "available"
	StatusComingSoon = "coming_soon"
	StatusBeta       = "beta"
)

// Manifest is a connector's declaration, as far as the runtime reads it.
type Manifest struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
	Status string `json:"status"`
}

// Connection is a resolved connection, opened only after the step was
// authorized. It is never logged, never persisted in firing state, and never
// sent to a model.
type Connection struct {
	ID          string
	OrgID       string
	Mode        string
	ConnectorID string
	// Handle is the opened connection the adapter needs (its authenticated
	// client). Its shape belongs to the connector framework.
	Handle any
}

// String keeps a Connection's secret out of any accidental %v.
func (c Connection) String() string { return "connection " + c.ID }

// Scope narrows metadata to part of an account (a Procore project, a drive).
type Scope map[string]string

// Catalog is the objects and fields a connection offers.
type Catalog struct {
	Objects []Object `json:"objects"`
}

// Object is one object type a connector works on.
type Object struct {
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`
}

// Fields returns an object's fields by name.
func (c Catalog) Fields(object string) ([]Field, bool) {
	for _, o := range c.Objects {
		if o.Name == object {
			return o.Fields, true
		}
	}
	return nil, false
}

// Operations a Request performs.
const (
	OpLookup = "lookup"
	OpCreate = "create"
	OpUpdate = "update"
	OpDelete = "delete"
	OpCall   = "call"
)

// Request is one node operation against a connector.
type Request struct {
	Object         string         `json:"object,omitempty"`
	Operation      string         `json:"operation"`
	Params         map[string]any `json:"params,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// Response is a connector's result. Indeterminate means the connector could
// not tell whether a write landed; the runtime then verifies, never retries.
type Response struct {
	Output        map[string]any `json:"output,omitempty"`
	Indeterminate bool           `json:"indeterminate,omitempty"`
}

// Observation is what a Verify read found.
type Observation struct {
	// Applied reports whether the write is visible in the target system.
	Applied bool `json:"applied"`
	// Fields are the observed values of the written record.
	Fields map[string]any `json:"fields,omitempty"`
	// Mismatches names written fields that read back different, so a Verify
	// step fails even when the record exists.
	Mismatches []string `json:"mismatches,omitempty"`
}

// Code is the closed set of connector outcomes an error maps to.
type Code string

// The error codes.
const (
	CodeBadInput       Code = "bad_input"
	CodeNotFound       Code = "not_found"
	CodeRejected       Code = "rejected"
	CodeUnavailable    Code = "unavailable"
	CodeUnknownOutcome Code = "unknown_outcome"
	// CodeNotConfigured is not a connector outcome but a runtime one: the
	// step needs something this deployment does not have (a connector, a
	// customer worker). It never retries.
	CodeNotConfigured Code = "not_configured"
	// CodeNeedsReconnect is a runtime outcome too: the app's sign-in stopped
	// working. The step pauses until someone reconnects the app, then goes on.
	CodeNeedsReconnect Code = "needs_reconnect"
)

// Error is a connector or runtime failure carrying its closed code.
type Error struct {
	Code    Code
	Message string
	Err     error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

// Errorf builds an Error with a formatted message.
func Errorf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// CodeOf maps an error to the closed set. An error carrying no code is
// unavailable (the system could not be reached or answered oddly), except that
// a formula failure is bad input.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if errors.Is(err, ErrEval) {
		return CodeBadInput
	}
	return CodeUnavailable
}
