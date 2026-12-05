// Package ir defines the language-neutral intermediate representation that sits
// between the OpenAPI contract and the per-language renderers. Parsing OpenAPI
// is the frontend's job; the renderers only ever see this IR. Keeping the IR
// small and Shadway-specific is what lets the renderers stay small: they emit
// one well-known API, not every shape OpenAPI can express.
package ir

// API is the whole SDK surface derived from one contract document.
type API struct {
	Title      string
	APIVersion string // the Shadway-Version date stamp, e.g. "2026-08-12"
	Security   Security
	Resources  []*Resource // top-level resource clients, each possibly nested
	Schemas    []*Schema   // named component schemas, in declaration order
	ErrorType  *Schema     // the schema of the default error response body
}

// Security describes the single credential the SDK sends. The contract test
// already guarantees exactly one apiKey scheme, so this is deliberately narrow.
type Security struct {
	SchemeName string // "apiKey"
	In         string // "header"
	HeaderName string // the wire header, e.g. "Authorization"
}

// Resource is an ergonomic grouping of operations, e.g. mandates or
// mandates.events. Nesting comes from the dotted x-shadway-sdk.resource value.
type Resource struct {
	Name       string // leaf segment, e.g. "events"
	FullName   string // dotted path, e.g. "mandates.events"
	Operations []*Operation
	Children   []*Resource
}

// Operation is one SDK method. HTTP details (method, path, encoding) and derived
// semantics (idempotency, pagination, streaming) are resolved here so renderers
// never re-derive them from the raw contract.
type Operation struct {
	ID          string // operationId
	SDKMethod   string // ergonomic method name from x-shadway-sdk.method
	HTTPMethod  string // GET, POST, ...
	Path        string // /v1/mandates/{mandate_id}
	Summary     string
	Description string

	PathParams   []*Param
	QueryParams  []*Param
	HeaderParams []*Param
	RequestBody  *Body

	Success *Response // the primary success response

	Idempotent bool        // derived: every non-GET carries Idempotency-Key
	Pagination *Pagination // non-nil for cursor-paginated list operations
	Stream     *Stream     // non-nil for SSE streaming operations
	Redirect   bool        // success is a 3xx redirect to a signed content URL
}

// Param is a path, query, or header parameter.
type Param struct {
	Name        string
	In          string // path, query, header
	Required    bool
	Schema      *Schema
	Style       string // form, simple, ... (query serialization)
	Explode     bool
	Description string
}

// BodyKind is how a request or response body is carried on the wire. It drives
// the transport's body handling, which is an explicit abstraction rather than a
// JSON-only assumption.
type BodyKind string

const (
	BodyEmpty     BodyKind = "empty"     // no body (e.g. 204)
	BodyJSON      BodyKind = "json"      // application/json
	BodyMultipart BodyKind = "multipart" // multipart/form-data (file upload)
	BodyBinary    BodyKind = "binary"    // opaque bytes (pdf, octet-stream, text)
	BodyStream    BodyKind = "stream"    // text/event-stream (SSE)
)

// Body describes a request or response payload and how it is encoded.
type Body struct {
	Kind        BodyKind
	ContentType string  // the concrete media type from the contract
	Schema      *Schema // the decoded/encoded type; nil for opaque binary
	Required    bool
}

// Response is a success response. Errors are uniform and modeled once on API.
type Response struct {
	Status string // "200", "201", "204"
	Body   *Body
}

// Pagination captures the one cursor scheme the contract uses everywhere.
type Pagination struct {
	CursorParam    string // request query param carrying the cursor, "after"
	NextCursorPath string // JSONPath to the next cursor, "$.next_cursor"
	ItemsField     string // response field holding the page items, "data"
}

// Stream marks an SSE operation and names the event type it yields.
type Stream struct {
	EventSchema *Schema // the discriminated Event union carried by each frame
}

// Kind is the category of a Schema. It is the closed set of shapes the contract
// uses; anything outside it makes the frontend fail rather than emit `any`.
type Kind int

const (
	KindRef      Kind = iota + 1 // reference to a named schema (see Ref)
	KindObject                   // object with properties
	KindMap                      // object used as a string-keyed map
	KindArray                    // array of Items
	KindString                   // plain string
	KindInteger                  // integer (see Format for int64)
	KindNumber                   // floating point
	KindBoolean                  // boolean
	KindEnum                     // closed-ish string enum (forward compatible)
	KindConst                    // single-valued literal (union discriminator tag)
	KindDateTime                 // string, format: date-time
	KindDate                     // string, format: date
	KindBinary                   // string, format: binary
	KindUnion                    // discriminated oneOf
	KindAllOf                    // composition; renderers extend or flatten AllOf
	KindAny                      // an empty schema: an arbitrary JSON value
	KindNull                     // the null type (only inside null-wrappers)
)

// Schema is the type model. A named component schema has Name set; a reference
// to one has Kind KindRef and Ref set. Nullable is normalized from every spelling
// the contract uses into a single flag.
type Schema struct {
	Name        string // non-empty only for named component schemas
	Ref         string // target name when Kind == KindRef
	Kind        Kind
	Nullable    bool
	Format      string // int64, uri, date-time, ...
	Description string

	// Object / map.
	Fields               []*Field
	AdditionalProperties *Schema // map value type when Kind == KindMap

	// Array.
	Items *Schema

	// Enum / const.
	EnumValues []string
	Const      string

	// Union (discriminated oneOf).
	Variants      []*Schema // each a KindRef to a variant schema
	Discriminator *Discriminator

	// Composition (allOf). Members are refs or inline objects; a renderer
	// extends (TS interfaces) or flattens (Go structs) them.
	AllOf []*Schema

	// Validation constraints carried through to codecs.
	Validation Validation
}

// Field is one property of an object schema.
type Field struct {
	Name        string // wire name (snake_case as authored)
	Schema      *Schema
	Required    bool
	ReadOnly    bool // present in output models only
	WriteOnly   bool // present in input models only
	Description string
}

// Discriminator maps a tag value to the variant schema name it selects.
type Discriminator struct {
	PropertyName string            // the tag field, "type"
	Mapping      map[string]string // tag value -> variant schema name
}

// Validation holds the constraints codecs enforce. Zero values mean "unset".
type Validation struct {
	Pattern   string
	MinLength *int
	MaxLength *int
	Minimum   *float64
	Maximum   *float64
	MinItems  *int
	MaxItems  *int
}
