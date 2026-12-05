package golang

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// baseType renders the non-pointer Go type for a schema value. Nullability and
// optionality are applied by valueType and fieldType, which wrap this in a pointer
// where a nil is how Go spells "absent" or "null".
func baseType(s *ir.Schema) string {
	switch s.Kind {
	case ir.KindRef:
		return s.Ref
	case ir.KindString, ir.KindDate, ir.KindConst, ir.KindEnum:
		return "string"
	case ir.KindInteger:
		return "int64"
	case ir.KindNumber:
		return "float64"
	case ir.KindBoolean:
		return "bool"
	case ir.KindDateTime:
		return "time.Time"
	case ir.KindBinary:
		return "[]byte"
	case ir.KindAny, ir.KindNull:
		return "any"
	case ir.KindArray:
		return "[]" + valueType(s.Items)
	case ir.KindMap:
		return "map[string]" + valueType(s.AdditionalProperties)
	case ir.KindObject:
		return inlineStructType(s)
	case ir.KindUnion:
		return unionValueType(s)
	case ir.KindAllOf:
		return inlineStructType(&ir.Schema{Kind: ir.KindObject, Fields: flattenAllOf(nil, s)})
	default:
		return "any"
	}
}

// valueType is a schema used as an array element or map value: base type, made a
// pointer when the value is nullable and the base is not already nil-bearing.
func valueType(s *ir.Schema) string {
	base := baseType(s)
	if s.Nullable && !nilBearing(s, base) {
		return "*" + base
	}
	return base
}

// fieldType is a struct field's Go type. A field becomes a pointer when it is
// optional (absent means nil) or nullable (null means nil) and its base type cannot
// itself carry nil. Slices, maps, and any already express absence as nil, so they
// stay unwrapped.
func fieldType(f *ir.Field) string {
	base := baseType(f.Schema)
	if (!f.Required || f.Schema.Nullable) && !nilBearing(f.Schema, base) {
		return "*" + base
	}
	return base
}

// nilBearing reports whether a base type already has a usable nil value, so wrapping
// it in a pointer would only add indirection without adding meaning.
func nilBearing(s *ir.Schema, base string) bool {
	switch s.Kind {
	case ir.KindArray, ir.KindMap, ir.KindAny, ir.KindNull, ir.KindBinary:
		return true
	}
	return strings.HasPrefix(base, "[]") || strings.HasPrefix(base, "map[") || base == "any"
}

// inlineStructType renders an anonymous struct for an inline object field. Named
// objects are declared once as top-level types; this covers the rare inline case.
func inlineStructType(s *ir.Schema) string {
	if len(s.Fields) == 0 {
		return "map[string]any"
	}
	var b strings.Builder
	b.WriteString("struct {\n")
	for _, f := range s.Fields {
		b.WriteString(exportedName(f.Name))
		b.WriteByte(' ')
		b.WriteString(fieldType(f))
		b.WriteByte(' ')
		b.WriteString(jsonTag(f))
		b.WriteByte('\n')
	}
	b.WriteString("}")
	return b.String()
}

// unionValueType renders a union used inline (as a field or element). A named union
// (Event, ExpandableApproval) is referenced by KindRef and never reaches here; this
// handles the string-value unions the contract uses inside arrays, e.g. the webhook
// subscribed_events list of EventType | "*", which is just its element enum type.
func unionValueType(s *ir.Schema) string {
	if s.Discriminator == nil {
		if t, ok := stringUnionType(s); ok {
			return t
		}
	}
	return "any"
}

// stringUnionType resolves an untagged union whose branches are all strings. When a
// single named string type carries the union (the rest being literal constants like
// "*"), that type names the whole union; otherwise it degrades to string.
func stringUnionType(s *ir.Schema) (string, bool) {
	named := ""
	for _, v := range s.Variants {
		switch v.Kind {
		case ir.KindConst, ir.KindString, ir.KindEnum:
			// a literal or bare string branch contributes no name
		case ir.KindRef:
			if named != "" {
				return "string", true
			}
			named = v.Ref
		default:
			return "", false
		}
	}
	if named != "" {
		return named, true
	}
	return "string", true
}

// jsonTag builds the struct tag for a field. Optional fields carry omitempty so an
// absent value is not serialized; a required-but-nullable field omits omitempty so
// an explicit null still crosses the wire.
func jsonTag(f *ir.Field) string {
	tag := f.Name
	if !f.Required {
		tag += ",omitempty"
	}
	return "`json:" + goString(tag) + "`"
}
