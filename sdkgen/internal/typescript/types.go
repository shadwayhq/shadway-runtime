package typescript

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// openStringSuffix keeps an enum or discriminator open at the type level: a union
// with `(string & {})` still autocompletes the known literals but also accepts a
// future server value without a type error. This is the forward-compatibility
// convention the capability matrix mandates for enums, applied to discriminators
// too so a new event type never fails to type-check on an older SDK.
const openStringSuffix = ` | (string & {})`

// typeExpr renders the structural TypeScript type of a schema, for use in a field,
// array element, map value, or union member. It never emits a top-level
// declaration; named types are referenced by name and declared once in models.ts.
func typeExpr(s *ir.Schema) string {
	return withNull(baseTypeExpr(s), s.Nullable)
}

func baseTypeExpr(s *ir.Schema) string {
	switch s.Kind {
	case ir.KindRef:
		return s.Ref
	case ir.KindString, ir.KindDate:
		return "string"
	case ir.KindInteger, ir.KindNumber:
		return "number"
	case ir.KindBoolean:
		return "boolean"
	case ir.KindDateTime:
		return "Date"
	case ir.KindBinary:
		return "Blob | Uint8Array"
	case ir.KindConst:
		return quote(s.Const)
	case ir.KindEnum:
		return enumExpr(s.EnumValues)
	case ir.KindAny:
		return "unknown"
	case ir.KindNull:
		return "null"
	case ir.KindArray:
		return arrayExpr(s.Items)
	case ir.KindMap:
		return "{ [key: string]: " + typeExpr(s.AdditionalProperties) + " }"
	case ir.KindObject:
		return inlineObjectExpr(s)
	case ir.KindUnion:
		return unionExpr(s)
	case ir.KindAllOf:
		return allOfExpr(s)
	default:
		return "unknown"
	}
}

func enumExpr(values []string) string {
	if len(values) == 0 {
		return "string"
	}
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = quote(v)
	}
	return strings.Join(parts, " | ") + openStringSuffix
}

func arrayExpr(items *ir.Schema) string {
	inner := typeExpr(items)
	if needsParens(inner) {
		return "(" + inner + ")[]"
	}
	return inner + "[]"
}

func unionExpr(s *ir.Schema) string {
	parts := make([]string, 0, len(s.Variants)+1)
	for _, v := range s.Variants {
		parts = append(parts, typeExpr(v))
	}
	// A discriminated union stays open: an unrecognized tag falls into a branch
	// carrying only the discriminator, so exhaustive switches keep a live default.
	if s.Discriminator != nil {
		parts = append(parts, unknownVariantExpr(s.Discriminator.PropertyName))
	}
	return strings.Join(parts, " | ")
}

// unknownVariantExpr is the catch-all branch of an open discriminated union. The
// discriminator is typed `string & {}` so it does not collapse the known literal
// tags in the union (which would break narrowing), and the index signature admits
// whatever fields a future variant carries.
func unknownVariantExpr(tag string) string {
	return "{ " + propName(tag) + ": string & {}; [key: string]: unknown }"
}

func allOfExpr(s *ir.Schema) string {
	parts := make([]string, 0, len(s.AllOf))
	for _, m := range s.AllOf {
		parts = append(parts, typeExpr(m))
	}
	return strings.Join(parts, " & ")
}

func inlineObjectExpr(s *ir.Schema) string {
	if len(s.Fields) == 0 {
		return "Record<string, never>"
	}
	parts := make([]string, 0, len(s.Fields))
	for _, f := range s.Fields {
		parts = append(parts, fieldSignature(f))
	}
	return "{ " + strings.Join(parts, "; ") + " }"
}

// fieldSignature renders one object property: an optional marker when the field is
// not required, and the null union folded in when the schema is nullable.
func fieldSignature(f *ir.Field) string {
	opt := ""
	if !f.Required {
		opt = "?"
	}
	return propName(f.Name) + opt + ": " + typeExpr(f.Schema)
}

func withNull(expr string, nullable bool) string {
	if !nullable {
		return expr
	}
	return expr + " | null"
}

// needsParens reports whether a type expression must be parenthesized before a
// `[]` array suffix, i.e. when it is a top-level union or intersection.
func needsParens(expr string) bool {
	depth := 0
	for _, r := range expr {
		switch r {
		case '(', '{', '[', '<':
			depth++
		case ')', '}', ']', '>':
			depth--
		case '|', '&':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}
