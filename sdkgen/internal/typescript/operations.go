package typescript

import (
	"regexp"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// pathParamPattern matches the {name} placeholders in a path template, in order.
var pathParamPattern = regexp.MustCompile(`\{([^}]+)\}`)

// renderOperations emits operations.ts: a static table of HTTP metadata the
// resources layer and transport read at call time. Keeping this as data (not
// generated methods) means the hand-written facade decides ergonomics while the
// wire contract stays generated and single-sourced.
func renderOperations(api *ir.API) string {
	s := newSrc()
	s.blank()
	s.line("// The pinned API date this SDK generates against, sent as Shadway-Version")
	s.line("// unless a caller overrides it. It tracks the contract, not the package version.")
	s.linef("export const API_VERSION = %s;", quote(api.APIVersion))
	s.blank()
	writeOperationTypes(s)
	s.blank()
	s.line("export const operations = {")
	s.push()
	for _, op := range flattenOperations(api) {
		writeOperationEntry(s, op)
	}
	s.pop()
	s.line("} as const satisfies Record<string, OperationSpec>;")
	s.blank()
	s.line("export type OperationId = keyof typeof operations;")
	return s.String()
}

func writeOperationTypes(s *src) {
	s.line(`export type BodyKind = "empty" | "json" | "multipart" | "binary" | "stream";`)
	s.blank()
	s.line("export interface QueryParamSpec {")
	s.push()
	s.line("readonly name: string;")
	s.line("readonly style: string;")
	s.line("readonly explode: boolean;")
	s.pop()
	s.line("}")
	s.blank()
	s.line("// Present only on cursor-paginated list operations; null otherwise.")
	s.line("export interface PaginationSpec {")
	s.push()
	s.line("readonly cursorParam: string;")
	s.line("readonly itemsField: string;")
	s.line("readonly nextCursorField: string;")
	s.pop()
	s.line("}")
	s.blank()
	s.line("export interface OperationSpec {")
	s.push()
	s.line("readonly id: string;")
	s.line("readonly method: string;")
	s.line("// Path template with {wire_name} placeholders, e.g. /v1/mandates/{mandate_id}.")
	s.line("readonly path: string;")
	s.line("// Placeholder names in path order; the caller substitutes each.")
	s.line("readonly pathParams: readonly string[];")
	s.line("readonly queryParams: readonly QueryParamSpec[];")
	s.line("readonly requestBody: BodyKind;")
	s.line("// Expected success content type, sent as the Accept header.")
	s.line("readonly accept: string;")
	s.line("// True for every mutation; the transport auto-attaches an Idempotency-Key.")
	s.line("readonly idempotent: boolean;")
	s.line("// True when success is a 3xx redirect to a signed content URL.")
	s.line("readonly redirect: boolean;")
	s.line("readonly stream: boolean;")
	s.line("readonly pagination: PaginationSpec | null;")
	s.pop()
	s.line("}")
}

func writeOperationEntry(s *src, op *ir.Operation) {
	s.linef("%s: {", propName(op.ID))
	s.push()
	s.linef("id: %s,", quote(op.ID))
	s.linef("method: %s,", quote(op.HTTPMethod))
	s.linef("path: %s,", quote(op.Path))
	s.linef("pathParams: [%s],", quoteList(pathParamNames(op.Path)))
	writeQueryParams(s, op.QueryParams)
	s.linef("requestBody: %s,", quote(requestBodyKind(op)))
	s.linef("accept: %s,", quote(acceptType(op)))
	s.linef("idempotent: %t,", op.Idempotent)
	s.linef("redirect: %t,", op.Redirect)
	s.linef("stream: %t,", op.Stream != nil)
	writePagination(s, op.Pagination)
	s.pop()
	s.line("},")
}

func writeQueryParams(s *src, params []*ir.Param) {
	if len(params) == 0 {
		s.line("queryParams: [],")
		return
	}
	s.line("queryParams: [")
	s.push()
	for _, p := range params {
		s.linef("{ name: %s, style: %s, explode: %t },", quote(p.Name), quote(p.Style), p.Explode)
	}
	s.pop()
	s.line("],")
}

func writePagination(s *src, p *ir.Pagination) {
	if p == nil {
		s.line("pagination: null,")
		return
	}
	s.linef("pagination: { cursorParam: %s, itemsField: %s, nextCursorField: %s },",
		quote(p.CursorParam), quote(p.ItemsField), quote(nextCursorField(p.NextCursorPath)))
}

// flattenOperations returns every operation across the resource tree in a stable
// order: resources in contract declaration order, depth-first, each resource's
// operations in declaration order. Determinism here is what makes the golden
// output stable.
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

func requestBodyKind(op *ir.Operation) string {
	if op.RequestBody == nil {
		return string(ir.BodyEmpty)
	}
	return string(op.RequestBody.Kind)
}

// acceptType is the media type the SDK asks for on success. Streaming and binary
// carry their own content types; everything else is JSON, including redirects
// whose eventual content is fetched separately.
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

// nextCursorField strips the JSONPath prefix the IR carries ("$.next_cursor") down
// to the bare response field name the runtime reads.
func nextCursorField(jsonPath string) string {
	if len(jsonPath) > 2 && jsonPath[:2] == "$." {
		return jsonPath[2:]
	}
	return jsonPath
}

func quoteList(items []string) string {
	out := ""
	for i, it := range items {
		if i > 0 {
			out += ", "
		}
		out += quote(it)
	}
	return out
}
