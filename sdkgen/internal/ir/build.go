package ir

import (
	"fmt"
	"sort"
	"strings"

	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
	"github.com/pb33f/libopenapi/orderedmap"
)

// Transport-managed headers. They are supplied by the runtime on every request,
// so they are recorded as operation semantics (Idempotent) rather than surfaced
// as user-facing method parameters.
const (
	headerIdempotencyKey = "Idempotency-Key"
	headerShadwayVersion = "Shadway-Version"
)

// Build walks the resolved contract into the IR, deriving idempotency,
// pagination, and streaming from the contract's universal rules and enforcing
// the invariants that keep the SDK shape uniform.
func Build(doc *v3.Document) (*API, error) {
	b := &builder{doc: doc, byName: map[string]*Resource{}}
	return b.build()
}

type builder struct {
	doc    *v3.Document
	api    *API
	byName map[string]*Resource
}

func (b *builder) build() (*API, error) {
	b.api = &API{}
	if info := b.doc.Info; info != nil {
		b.api.Title = info.Title
		b.api.APIVersion = info.Version
	}
	if err := b.buildSecurity(); err != nil {
		return nil, err
	}
	if err := b.buildSchemas(); err != nil {
		return nil, err
	}
	if err := b.buildOperations(); err != nil {
		return nil, err
	}
	return b.api, nil
}

func (b *builder) buildSecurity() error {
	if b.doc.Components == nil || b.doc.Components.SecuritySchemes == nil {
		return fmt.Errorf("contract has no security schemes")
	}
	scheme := b.doc.Components.SecuritySchemes.GetOrZero("apiKey")
	if scheme == nil {
		return fmt.Errorf("contract must define the apiKey security scheme")
	}
	sec := Security{SchemeName: "apiKey", In: "header"}
	switch {
	case scheme.Type == "http" && scheme.Scheme == "bearer":
		sec.HeaderName = "Authorization"
	case scheme.Type == "apiKey":
		sec.In = scheme.In
		sec.HeaderName = scheme.Name
	default:
		return fmt.Errorf("unsupported apiKey scheme type %q/%q", scheme.Type, scheme.Scheme)
	}
	b.api.Security = sec
	return nil
}

func (b *builder) buildSchemas() error {
	if b.doc.Components == nil || b.doc.Components.Schemas == nil {
		return nil
	}
	for name, proxy := range b.doc.Components.Schemas.FromOldest() {
		s := proxy.Schema()
		if s == nil {
			return fmt.Errorf("component schema %q did not resolve", name)
		}
		converted, err := convertSchema(s)
		if err != nil {
			return fmt.Errorf("schema %q: %w", name, err)
		}
		converted.Name = name
		b.api.Schemas = append(b.api.Schemas, converted)
	}
	return nil
}

func (b *builder) buildOperations() error {
	if b.doc.Paths == nil || b.doc.Paths.PathItems == nil {
		return fmt.Errorf("contract has no paths")
	}
	for path, item := range b.doc.Paths.PathItems.FromOldest() {
		for _, mo := range operationsOf(item) {
			if err := b.buildOperation(path, mo.method, item, mo.op); err != nil {
				return fmt.Errorf("%s %s: %w", mo.method, path, err)
			}
		}
	}
	return nil
}

func (b *builder) buildOperation(path, method string, item *v3.PathItem, op *v3.Operation) error {
	meta, err := shadwaySDKMeta(op)
	if err != nil {
		return err
	}
	if meta.Resource == "" || meta.Method == "" {
		return fmt.Errorf("missing x-shadway-sdk resource/method mapping")
	}

	o := &Operation{
		ID:          op.OperationId,
		SDKMethod:   meta.Method,
		HTTPMethod:  method,
		Path:        path,
		Summary:     op.Summary,
		Description: op.Description,
		Idempotent:  method != "GET",
	}

	idempotencySeen := false
	for _, p := range allParams(item, op) {
		switch p.Name {
		case headerIdempotencyKey:
			idempotencySeen = true
			continue // transport-managed, not a user parameter
		case headerShadwayVersion:
			continue // transport-managed, not a user parameter
		}
		param, err := convertParam(p)
		if err != nil {
			return err
		}
		switch p.In {
		case "path":
			o.PathParams = append(o.PathParams, param)
		case "query":
			o.QueryParams = append(o.QueryParams, param)
		case "header":
			o.HeaderParams = append(o.HeaderParams, param)
		default:
			return fmt.Errorf("parameter %q has unsupported location %q", p.Name, p.In)
		}
	}

	if o.Idempotent && !idempotencySeen {
		return fmt.Errorf("mutation is missing the %s parameter", headerIdempotencyKey)
	}

	if op.RequestBody != nil {
		body, err := b.convertBody(op.RequestBody.Content)
		if err != nil {
			return fmt.Errorf("request body: %w", err)
		}
		body.Required = boolValue(op.RequestBody.Required)
		o.RequestBody = body
	}

	if err := b.buildResponse(o, op); err != nil {
		return err
	}

	if strings.HasPrefix(op.OperationId, "list") {
		if !hasQueryParam(o, "after") {
			return fmt.Errorf("list operation is missing the `after` cursor parameter")
		}
		o.Pagination = &Pagination{CursorParam: "after", NextCursorPath: "$.next_cursor", ItemsField: "data"}
	}

	b.resource(meta.Resource).Operations = append(b.resource(meta.Resource).Operations, o)
	return nil
}

func (b *builder) buildResponse(o *Operation, op *v3.Operation) error {
	if op.Responses == nil {
		return fmt.Errorf("operation has no responses")
	}
	if b.api.ErrorType == nil && op.Responses.Default != nil {
		if body, err := b.convertBody(op.Responses.Default.Content); err == nil && body.Schema != nil {
			b.api.ErrorType = body.Schema
		}
	}
	code, resp := primarySuccess(op.Responses)
	if resp == nil {
		return fmt.Errorf("operation has no success response")
	}
	o.Redirect = strings.HasPrefix(code, "3")
	body, err := b.convertBody(resp.Content)
	if err != nil {
		return fmt.Errorf("response %s: %w", code, err)
	}
	o.Success = &Response{Status: code, Body: body}
	if body.Kind == BodyStream {
		if body.Schema == nil {
			return fmt.Errorf("streaming response %s has no event schema", code)
		}
		o.Stream = &Stream{EventSchema: body.Schema}
	}
	return nil
}

// convertBody picks the single media type a body declares and maps it to a body
// kind. The contract never lists more than one media type per body, so the first
// entry is authoritative.
func (b *builder) convertBody(content *orderedmap.Map[string, *v3.MediaType]) (*Body, error) {
	if content == nil || content.Len() == 0 {
		return &Body{Kind: BodyEmpty}, nil
	}
	for mediaType, mt := range content.FromOldest() {
		kind, err := bodyKind(mediaType)
		if err != nil {
			return nil, err
		}
		body := &Body{Kind: kind, ContentType: mediaType}
		if mt.Schema != nil && kind != BodyBinary {
			schema, err := convertProxy(mt.Schema)
			if err != nil {
				return nil, err
			}
			body.Schema = schema
		}
		return body, nil
	}
	return &Body{Kind: BodyEmpty}, nil
}

func (b *builder) resource(fullName string) *Resource {
	if r, ok := b.byName[fullName]; ok {
		return r
	}
	segments := strings.Split(fullName, ".")
	name := segments[len(segments)-1]
	r := &Resource{Name: name, FullName: fullName}
	b.byName[fullName] = r
	if len(segments) == 1 {
		b.api.Resources = append(b.api.Resources, r)
		return r
	}
	parent := b.resource(strings.Join(segments[:len(segments)-1], "."))
	parent.Children = append(parent.Children, r)
	return r
}

// Contract helpers.

type sdkMeta struct {
	Resource string `yaml:"resource"`
	Method   string `yaml:"method"`
}

func shadwaySDKMeta(op *v3.Operation) (sdkMeta, error) {
	var meta sdkMeta
	if op.Extensions == nil {
		return meta, fmt.Errorf("operation has no extensions")
	}
	node := op.Extensions.GetOrZero("x-shadway-sdk")
	if node == nil {
		return meta, fmt.Errorf("operation has no x-shadway-sdk mapping")
	}
	if err := node.Decode(&meta); err != nil {
		return meta, fmt.Errorf("decode x-shadway-sdk: %w", err)
	}
	return meta, nil
}

// operationsOf returns the HTTP methods an item defines, in a stable order.
// methodOp pairs an HTTP method with its operation so a path item's operations
// can be iterated in a fixed order.
type methodOp struct {
	method string
	op     *v3.Operation
}

// operationsOf returns a path item's operations in a stable method order. Map
// iteration is randomized, so fixing the order here is what keeps IR construction
// (and therefore the generated output) byte-identical across runs.
func operationsOf(item *v3.PathItem) []methodOp {
	candidates := []methodOp{
		{"GET", item.Get},
		{"POST", item.Post},
		{"PUT", item.Put},
		{"PATCH", item.Patch},
		{"DELETE", item.Delete},
	}
	out := make([]methodOp, 0, len(candidates))
	for _, c := range candidates {
		if c.op != nil {
			out = append(out, c)
		}
	}
	return out
}

// allParams merges path-item and operation parameters. Operation parameters win
// on name+location collisions, matching OpenAPI's override rule.
func allParams(item *v3.PathItem, op *v3.Operation) []*v3.Parameter {
	seen := map[string]bool{}
	var out []*v3.Parameter
	for _, p := range op.Parameters {
		out = append(out, p)
		seen[p.In+" "+p.Name] = true
	}
	for _, p := range item.Parameters {
		if !seen[p.In+" "+p.Name] {
			out = append(out, p)
		}
	}
	return out
}

func convertParam(p *v3.Parameter) (*Param, error) {
	if p.Schema == nil {
		return nil, fmt.Errorf("parameter %q has no schema", p.Name)
	}
	schema, err := convertProxy(p.Schema)
	if err != nil {
		return nil, fmt.Errorf("parameter %q: %w", p.Name, err)
	}
	return &Param{
		Name:        p.Name,
		In:          p.In,
		Required:    boolValue(p.Required),
		Schema:      schema,
		Style:       p.Style,
		Explode:     boolValue(p.Explode),
		Description: p.Description,
	}, nil
}

func hasQueryParam(o *Operation, name string) bool {
	for _, p := range o.QueryParams {
		if p.Name == name {
			return true
		}
	}
	return false
}

// primarySuccess returns the operation's single success response: the lowest 2xx
// if any, otherwise the lowest 3xx (the content-download redirects).
func primarySuccess(responses *v3.Responses) (string, *v3.Response) {
	if responses.Codes == nil {
		return "", nil
	}
	var success, redirects []string
	for code := range responses.Codes.FromOldest() {
		switch {
		case strings.HasPrefix(code, "2"):
			success = append(success, code)
		case strings.HasPrefix(code, "3"):
			redirects = append(redirects, code)
		}
	}
	if len(success) == 0 {
		success = redirects
	}
	if len(success) == 0 {
		return "", nil
	}
	sort.Strings(success)
	return success[0], responses.Codes.GetOrZero(success[0])
}

func bodyKind(mediaType string) (BodyKind, error) {
	switch mediaType {
	case "application/json":
		return BodyJSON, nil
	case "multipart/form-data":
		return BodyMultipart, nil
	case "text/event-stream":
		return BodyStream, nil
	case "application/pdf", "application/zip", "application/octet-stream", "text/plain":
		return BodyBinary, nil
	default:
		return "", fmt.Errorf("unsupported media type %q", mediaType)
	}
}
