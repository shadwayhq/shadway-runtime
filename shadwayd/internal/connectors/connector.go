package connectors

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"time"
)

// Registry looks up connectors by id ("google_sheets", "microsoft_excel", ...).
type Registry interface {
	Get(id string) (Connector, bool)
	List() []Manifest // includes coming_soon entries
}

// Connector is one app's adapter.
type Connector interface {
	Manifest() Manifest
	// Metadata lists objects/fields for a connection (builder + editor pickers).
	Metadata(ctx context.Context, conn Connection, scope Scope) (Catalog, error)
	// Do performs one node operation. Exactly-once is the caller's fence;
	// Do must honor req.IdempotencyKey per the manifest's idempotency strategy.
	Do(ctx context.Context, conn Connection, req Request) (Response, error)
	// Verify reads back the result of a prior write for a Verify node.
	Verify(ctx context.Context, conn Connection, req Request, prior Response) (Observation, error)
}

// The operations a node can perform on an object.
const (
	OpLookup = "lookup"
	OpCreate = "create"
	OpUpdate = "update"
	OpDelete = "delete"
	OpCall   = "call"
)

// Request is one node operation. Object names a manifest object; Operation is
// one of lookup, create, update, delete or call (Params["operation"] then
// names the manifest operation). IdempotencyKey is required for every write.
type Request struct {
	Object         string         `json:"object"`
	Operation      string         `json:"operation"`
	Params         map[string]any `json:"params,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

// Write reports whether the request changes the external system.
func (r Request) Write() bool {
	switch r.Operation {
	case OpCreate, OpUpdate, OpDelete, OpCall:
		return true
	}
	return false
}

// Response is the outcome of one operation. Output holds only declared,
// credential-free fields. Indeterminate is true exactly when a write may have
// landed but the connector cannot know; it always accompanies an
// unknown_outcome error.
type Response struct {
	Output        map[string]any `json:"output,omitempty"`
	Indeterminate bool           `json:"indeterminate,omitempty"`
}

// Observation is what a Verify read found. Found reports whether the written
// record exists; Matches whether every field the write set reads back equal.
// Mismatches names the fields that did not.
type Observation struct {
	Found      bool           `json:"found"`
	Matches    bool           `json:"matches"`
	Output     map[string]any `json:"output,omitempty"`
	Mismatches []string       `json:"mismatches,omitempty"`
}

// Scope selects where in a connection's account the builder is looking.
// Level names a manifest [ScopeLevel] whose options are wanted; an empty Level
// asks for the objects and fields reachable under Selected. Selected maps
// scope level keys to the ids already picked (for example site → drive).
type Scope struct {
	Level    string            `json:"level,omitempty"`
	Selected map[string]string `json:"selected,omitempty"`
	// Query narrows a long option list by name, when the vendor can search.
	Query string `json:"query,omitempty"`
}

// Catalog is the answer to a Metadata call: either the options at one scope
// level, or the objects and their fields under a complete selection.
type Catalog struct {
	Level   string       `json:"level,omitempty"`
	Options []Option     `json:"options,omitempty"`
	Objects []ObjectMeta `json:"objects,omitempty"`
	// Truncated reports that more options exist than were returned.
	Truncated bool `json:"truncated,omitempty"`
}

// Option is one pickable scope value, such as a site, a workbook or a sheet.
type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Detail is secondary text such as a path or an owner.
	Detail string `json:"detail,omitempty"`
}

// ObjectMeta describes one object as it exists in a connected account: a
// table's columns, a sheet's header row, a calendar's event fields.
type ObjectMeta struct {
	Name   string  `json:"name"`
	Label  string  `json:"label"`
	Fields []Field `json:"fields"`
}

// Connection is a resolved, authenticated connection. It is built by the
// connections service only for the executing path after an Allow verdict,
// and for the builder's metadata reads. It is never logged, serialized or
// shown to a model.
type Connection struct {
	ID          string
	OrgID       string
	Mode        string
	ConnectorID string
	// Settings are non-secret connection facts: the Microsoft tenant, the
	// account's email address, scope selections made at connect time.
	Settings map[string]string
	// HTTP sends requests with the connection's credentials attached,
	// refreshing them as needed, or through the auth broker. Connectors never
	// see a token.
	HTTP *http.Client
	// Now is the clock connectors read; nil means time.Now.
	Now func() time.Time
}

// Setting returns one non-secret setting.
func (c Connection) Setting(key string) string { return c.Settings[key] }

// Clock returns the connection's clock.
func (c Connection) Clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// WithSettings returns a copy of c whose settings also carry extra.
func (c Connection) WithSettings(extra map[string]string) Connection {
	merged := make(map[string]string, len(c.Settings)+len(extra))
	maps.Copy(merged, c.Settings)
	maps.Copy(merged, extra)
	c.Settings = merged
	return c
}

// String renders identifiers only.
func (c Connection) String() string {
	return fmt.Sprintf("connection(%s %s)", c.ConnectorID, c.ID)
}

// GoString keeps %#v from printing the client and its transport.
func (c Connection) GoString() string { return c.String() }

// LogValue keeps structured logs to identifiers.
func (c Connection) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.ID), slog.String("connector", c.ConnectorID))
}

// Format implements fmt.Formatter so every verb, including %+v, redacts.
func (c Connection) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte(c.String()))
}
