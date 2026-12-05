package artifact

import (
	"context"
	"errors"
	"io"
)

// Errors a Store returns. They are values so callers can match them across
// implementations.
var (
	// ErrNotFound is returned when an artifact, representation, or blob does
	// not exist within the caller's scope. Absence and non-existence are
	// indistinguishable by design.
	ErrNotFound = errors.New("artifact: not found")
	// ErrTooLarge is returned when a body exceeds the store's ceiling. The
	// store refuses rather than truncates: a truncated document is a different
	// document.
	ErrTooLarge = errors.New("artifact: content exceeds size ceiling")
	// ErrUnavailable is returned when no object store is configured. The
	// runtime fails closed: a capability that produced bytes with nowhere to put
	// them fails, never silently drops them.
	ErrUnavailable = errors.New("artifact: store unavailable")
	// ErrInvalidLocator is returned when a locator does not address a span the
	// store can excerpt.
	ErrInvalidLocator = errors.New("artifact: invalid locator")
)

// Scope is the tenant slice every store call is confined to. It is derived
// server-side from the operation, never trusted from a request.
type Scope struct {
	OrgID     string
	Mode      string
	MandateID string
}

// Create describes an artifact to store. ID is supplied by the caller because
// step-written rows need deterministic ids: a replayed step must find the row
// it wrote, not create a second.
type Create struct {
	ID        string
	Scope     Scope
	TaskID    string
	Kind      Kind
	MediaType string
	Filename  string
	Source    Source
	// OperationID records which durable operation wrote the artifact, for audit.
	OperationID string
}

// CreateRepresentation describes a derived representation to store.
type CreateRepresentation struct {
	ID         string
	ArtifactID string
	Kind       RepresentationKind
	MediaType  string
	Processor  string
	Page       *int
}

// Store keeps artifacts, their bytes, and their derived representations.
//
// Implementations stream bodies: Put reads r to the end, hashes as it goes,
// and refuses past the ceiling. A put whose id already exists returns the
// existing artifact unchanged (idempotent under retry); a put whose bytes and
// source identity match an existing artifact in the same scope returns that
// artifact instead of creating another.
type Store interface {
	Put(ctx context.Context, c Create, r io.Reader) (Artifact, error)
	Get(ctx context.Context, scope Scope, id string) (Artifact, error)
	// Open streams an artifact's bytes. The caller closes the reader.
	Open(ctx context.Context, scope Scope, id string) (io.ReadCloser, Artifact, error)
	PutRepresentation(ctx context.Context, scope Scope, c CreateRepresentation, r io.Reader) (Representation, error)
	GetRepresentation(ctx context.Context, scope Scope, id string) (Representation, error)
	// Representations lists an artifact's representations in a stable order.
	Representations(ctx context.Context, scope Scope, artifactID string) ([]Representation, error)
	// Excerpt resolves a locator to at most maxBytes of text.
	Excerpt(ctx context.Context, scope Scope, l Locator, maxBytes int) (string, error)
	Relate(ctx context.Context, scope Scope, rel Relation) error
	Relations(ctx context.Context, scope Scope, artifactID string) ([]Relation, error)
}
