package golang

import (
	"regexp"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// pathParamPattern matches the {name} placeholders in a path template, in order.
var pathParamPattern = regexp.MustCompile(`\{([^}]+)\}`)

// renderOperations emits the operation table: the HTTP metadata the hand-written
// facade and transport read at call time. Keeping this as data, not generated
// methods, lets the facade own ergonomics while the wire contract stays generated
// and single-sourced.
func renderOperations(api *ir.API) string {
	ops := flattenOperations(api)
	b := &builder{}
	b.blank()
	b.line("// APIVersion is the pinned API date this SDK generates against, sent as the")
	b.line("// Shadway-Version header unless a caller overrides it. It tracks the contract,")
	b.line("// not the module version.")
	b.linef("const APIVersion = %s", goString(api.APIVersion))
	b.blank()
	writeOperationTypes(b, ops)
	b.blank()
	b.line("// operations is the generated table of every SDK operation, addressed by the")
	b.line("// facade through its exported field names.")
	b.line("var operations = operationSet{")
	for _, op := range ops {
		writeOperationEntry(b, op)
	}
	b.line("}")
	return b.String()
}

func writeOperationTypes(b *builder, ops []*ir.Operation) {
	b.line("// BodyKind is how an operation carries its request body on the wire.")
	b.line("type BodyKind string")
	b.blank()
	b.line("const (")
	b.line(`BodyEmpty BodyKind = "empty"`)
	b.line(`BodyJSON BodyKind = "json"`)
	b.line(`BodyMultipart BodyKind = "multipart"`)
	b.line(`BodyBinary BodyKind = "binary"`)
	b.line(`BodyStream BodyKind = "stream"`)
	b.line(")")
	b.blank()
	b.line("// QueryParamSpec describes one query parameter's wire serialization.")
	b.line("type QueryParamSpec struct {")
	b.line("Name string")
	b.line("Style string")
	b.line("Explode bool")
	b.line("}")
	b.blank()
	b.line("// PaginationSpec is set on cursor-paginated list operations, nil otherwise.")
	b.line("type PaginationSpec struct {")
	b.line("CursorParam string")
	b.line("ItemsField string")
	b.line("NextCursorField string")
	b.line("}")
	b.blank()
	b.line("// OperationSpec is one operation's complete wire metadata.")
	b.line("type OperationSpec struct {")
	b.line("ID string")
	b.line("Method string")
	b.line("// Path is the template with {wire_name} placeholders, e.g. /v1/mandates/{mandate_id}.")
	b.line("Path string")
	b.line("// PathParams are placeholder names in path order; the caller substitutes each.")
	b.line("PathParams []string")
	b.line("QueryParams []QueryParamSpec")
	b.line("RequestBody BodyKind")
	b.line("// Accept is the success content type, sent as the Accept header.")
	b.line("Accept string")
	b.line("// Idempotent is true for every mutation; the transport attaches an Idempotency-Key.")
	b.line("Idempotent bool")
	b.line("// Redirect is true when success is a 3xx redirect to a signed content URL.")
	b.line("Redirect bool")
	b.line("Stream bool")
	b.line("Pagination *PaginationSpec")
	b.line("}")
	b.blank()
	b.line("// operationSet is the generated struct of all operations.")
	b.line("type operationSet struct {")
	// One field per operation, referenced by the facade.
	for _, op := range ops {
		b.linef("%s OperationSpec", exportedName(op.ID))
	}
	b.line("}")
}

func writeOperationEntry(b *builder, op *ir.Operation) {
	// The entry type is named explicitly: Go permits eliding a composite-literal type
	// only for array, slice, and map elements, never for a struct field's value.
	b.linef("%s: OperationSpec{", exportedName(op.ID))
	b.linef("ID: %s,", goString(op.ID))
	b.linef("Method: %s,", goString(op.HTTPMethod))
	b.linef("Path: %s,", goString(op.Path))
	if names := pathParamNames(op.Path); len(names) > 0 {
		b.linef("PathParams: %s,", stringSliceLiteral(names))
	}
	writeQueryParams(b, op.QueryParams)
	b.linef("RequestBody: %s,", bodyKindConst(op))
	b.linef("Accept: %s,", goString(acceptType(op)))
	if op.Idempotent {
		b.line("Idempotent: true,")
	}
	if op.Redirect {
		b.line("Redirect: true,")
	}
	if op.Stream != nil {
		b.line("Stream: true,")
	}
	writePagination(b, op.Pagination)
	b.line("},")
}

func writeQueryParams(b *builder, params []*ir.Param) {
	if len(params) == 0 {
		return
	}
	b.line("QueryParams: []QueryParamSpec{")
	for _, p := range params {
		b.linef("{Name: %s, Style: %s, Explode: %t},", goString(p.Name), goString(p.Style), p.Explode)
	}
	b.line("},")
}

func writePagination(b *builder, p *ir.Pagination) {
	if p == nil {
		return
	}
	b.linef("Pagination: &PaginationSpec{CursorParam: %s, ItemsField: %s, NextCursorField: %s},",
		goString(p.CursorParam), goString(p.ItemsField), goString(nextCursorField(p.NextCursorPath)))
}

// flattenOperations returns every operation across the resource tree in a stable
// order: resources in contract declaration order, depth-first, each resource's
// operations in declaration order. Determinism here is what makes the golden output
// stable, and it keeps the operationSet struct fields and the literal entries in
// lockstep.
func flattenOperations(api *ir.API) []*ir.Operation {
	var out []*ir.Operation
	var walk func(r *ir.Resource)
	walk = func(r *ir.Resource) {
		out = append(out, r.Operations...)
		for _, c := range r.Children {
			walk(c)
		}
	}
	for _, r := range api.Resources {
		walk(r)
	}
	return out
}

func pathParamNames(path string) []string {
	matches := pathParamPattern.FindAllStringSubmatch(path, -1)
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, m[1])
	}
	return names
}

func bodyKindConst(op *ir.Operation) string {
	kind := ir.BodyEmpty
	if op.RequestBody != nil {
		kind = op.RequestBody.Kind
	}
	switch kind {
	case ir.BodyJSON:
		return "BodyJSON"
	case ir.BodyMultipart:
		return "BodyMultipart"
	case ir.BodyBinary:
		return "BodyBinary"
	case ir.BodyStream:
		return "BodyStream"
	default:
		return "BodyEmpty"
	}
}

// acceptType is the media type the SDK asks for on success. Streaming and binary
// carry their own content types; everything else is JSON, including redirects whose
// eventual content is fetched separately.
func acceptType(op *ir.Operation) string {
	if op.Success != nil && op.Success.Body != nil {
		switch op.Success.Body.Kind {
		case ir.BodyStream, ir.BodyBinary:
			if op.Success.Body.ContentType != "" {
				return op.Success.Body.ContentType
			}
		}
	}
	return "application/json"
}

func nextCursorField(jsonPath string) string {
	if len(jsonPath) > 2 && jsonPath[:2] == "$." {
		return jsonPath[2:]
	}
	return jsonPath
}

func stringSliceLiteral(items []string) string {
	out := "[]string{"
	for i, it := range items {
		if i > 0 {
			out += ", "
		}
		out += goString(it)
	}
	return out + "}"
}
