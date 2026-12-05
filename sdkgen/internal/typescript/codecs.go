package typescript

import (
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// A codec is a Zod schema that both validates and translates between the wire and
// the public model. Two directions per named schema:
//
//   - inbound  (decode a response): wire snake_case -> public camelCase, hydrating
//     Date fields, tolerating unknown additive properties so a newer server never
//     breaks an older SDK.
//   - outbound (encode a request):  public camelCase -> wire snake_case, strict so
//     a typo in developer input is caught before it leaves the process.
//
// The strict/tolerant asymmetry (review gate #8) is purely a function of
// direction, which is why every schema gets both codecs and neither needs to know
// whether it is "an input" or "an output".
type direction int

const (
	inbound direction = iota
	outbound
)

func (d direction) suffix() string {
	if d == inbound {
		return "Inbound"
	}
	return "Outbound"
}

// codecName is the exported const for a schema's codec in one direction, e.g.
// mandateInbound / mandateCreateParamsOutbound.
func codecName(schemaName string, d direction) string {
	return camel(schemaName) + d.suffix()
}

type codecGen struct {
	byName map[string]*ir.Schema
}

func renderCodecs(api *ir.API) string {
	g := &codecGen{byName: map[string]*ir.Schema{}}
	for _, s := range api.Schemas {
		g.byName[s.Name] = s
	}

	s := newSrc()
	s.blank()
	s.line(`import * as z from "zod";`)
	s.blank()
	s.line(`import type * as models from "./models.js";`)
	for _, schema := range api.Schemas {
		s.blank()
		g.writeCodec(s, schema, inbound)
		s.blank()
		g.writeCodec(s, schema, outbound)
	}
	return s.String()
}

// writeCodec emits one exported codec const. Object and composition schemas are
// written multi-line for readability; everything else is a one-liner.
func (g *codecGen) writeCodec(s *src, schema *ir.Schema, d direction) {
	name := codecName(schema.Name, d)
	switch {
	case schema.Kind == ir.KindObject:
		g.writeObjectCodec(s, name, schema.Name, schema.Fields, d)
	case schema.Kind == ir.KindAllOf:
		g.writeObjectCodec(s, name, schema.Name, g.flattenFields(schema), d)
	case schema.Kind == ir.KindUnion:
		// Zod 4's ZodType is invariant in its output, so a concrete
		// ZodUnion does not assign to z.ZodType<T> even when the parsed value
		// matches T. Cast through unknown to declare the codec's public output
		// type; the union branches still validate at runtime.
		s.linef("export const %s =", name)
		s.push()
		s.linef("%s as unknown as z.ZodType<models.%s>;",
			wrapNullableCodec(g.unionCodec(schema, d), schema.Nullable), schema.Name)
		s.pop()
	default:
		// valueCodec folds in the schema's own nullability for scalars, arrays,
		// maps, enums, and refs.
		s.linef("export const %s = %s;", name, g.valueCodec(schema, d))
	}
}

// writeObjectCodec emits a validating object codec plus the key-remapping
// transform. The z.object keys are the source-side names (wire for inbound, camel
// for outbound); the transform produces the target-side object.
func (g *codecGen) writeObjectCodec(s *src, constName, modelName string, fields []*ir.Field, d direction) {
	if len(fields) == 0 {
		// An empty object still round-trips; keep it strict outbound.
		expr := "z.object({})"
		if d == outbound {
			expr += ".strict()"
		}
		s.linef("export const %s = %s;", constName, expr)
		return
	}
	s.linef("export const %s = z", constName)
	s.push()
	s.line(".object({")
	s.push()
	for _, f := range fields {
		s.linef("%s: %s,", g.objectKey(f, d), g.fieldValueCodec(f, d))
	}
	s.pop()
	if d == outbound {
		s.line("})")
		s.line(".strict()")
	} else {
		s.line("})")
	}
	g.writeTransform(s, modelName, fields, d)
	s.pop()
}

// writeTransform emits the .transform(...) that renames keys across the wire
// boundary. When every field is required the transform is a single returned object
// literal. When any field is optional it uses statement form: build the object with
// the required fields, then assign each optional field only when it is present. This
// keeps an absent field from ever materializing as an explicit `undefined` (which
// exactOptionalPropertyTypes rejects) without a spread (which the linter flags).
func (g *codecGen) writeTransform(s *src, modelName string, fields []*ir.Field, d direction) {
	if !hasOptional(fields) {
		ret := ""
		if d == inbound {
			ret = ": models." + modelName
		}
		s.linef(".transform((o)%s => ({", ret)
		s.push()
		for _, f := range fields {
			s.linef("%s: %s,", g.targetKey(f, d), g.sourceAccess(f, d))
		}
		s.pop()
		s.line("}));")
		return
	}

	typeAnn := "Record<string, unknown>"
	if d == inbound {
		typeAnn = "models." + modelName
	}
	s.line(".transform((o) => {")
	s.push()
	s.linef("const out: %s = {", typeAnn)
	s.push()
	for _, f := range fields {
		if f.Required {
			s.linef("%s: %s,", g.targetKey(f, d), g.sourceAccess(f, d))
		}
	}
	s.pop()
	s.line("};")
	for _, f := range fields {
		if !f.Required {
			s.linef("if (%s !== undefined) %s = %s;", g.sourceAccess(f, d), g.targetAssign(f, d), g.sourceAccess(f, d))
		}
	}
	s.line("return out;")
	s.pop()
	s.line("});")
}

func hasOptional(fields []*ir.Field) bool {
	for _, f := range fields {
		if !f.Required {
			return true
		}
	}
	return false
}

// targetAssign is the assignment target on the built `out` object for an optional
// field, e.g. out["createdAt"] (inbound) or out["created_at"] (outbound). It always
// uses bracket notation: the outbound `out` is typed as an index signature, where
// dot access trips noPropertyAccessFromIndexSignature, and bracket access is equally
// valid on the concrete inbound type.
func (g *codecGen) targetAssign(f *ir.Field, d direction) string {
	return "out[" + quote(g.rawTargetKey(f, d)) + "]"
}

// rawTargetKey is the unquoted property name on the target side of the transform.
func (g *codecGen) rawTargetKey(f *ir.Field, d direction) string {
	if d == inbound {
		return camel(f.Name)
	}
	return f.Name
}

// objectKey is the property name on the source side of the object codec.
func (g *codecGen) objectKey(f *ir.Field, d direction) string {
	if d == inbound {
		return objKeyLiteral(f.Name) // wire snake
	}
	return objKeyLiteral(camel(f.Name)) // public camel
}

// sourceAccess reads a field off the parsed object `o` on the source side.
func (g *codecGen) sourceAccess(f *ir.Field, d direction) string {
	key := f.Name
	if d == outbound {
		key = camel(f.Name)
	}
	return memberAccess("o", key)
}

// targetKey is the quoted-if-needed property name on the target side of the
// transform, for use as an object-literal key.
func (g *codecGen) targetKey(f *ir.Field, d direction) string {
	return objKeyLiteral(g.rawTargetKey(f, d))
}

// fieldValueCodec is a field's value codec with optionality applied. Nullability
// is folded into valueCodec; .optional() is added here for non-required fields.
func (g *codecGen) fieldValueCodec(f *ir.Field, d direction) string {
	expr := g.valueCodec(f.Schema, d)
	if !f.Required {
		expr += ".optional()"
	}
	return expr
}

// valueCodec renders the Zod codec for a schema used as a value.
func (g *codecGen) valueCodec(s *ir.Schema, d direction) string {
	return wrapNullableCodec(g.baseValueCodec(s, d), s.Nullable)
}

func (g *codecGen) baseValueCodec(s *ir.Schema, d direction) string {
	switch s.Kind {
	case ir.KindRef:
		return fmt.Sprintf("z.lazy(() => %s)", codecName(s.Ref, d))
	case ir.KindString, ir.KindDate:
		return "z.string()"
	case ir.KindEnum:
		// Open enum: accept any string so a new server value decodes cleanly.
		return "z.string()"
	case ir.KindConst:
		return "z.literal(" + quote(s.Const) + ")"
	case ir.KindInteger, ir.KindNumber:
		return "z.number()"
	case ir.KindBoolean:
		return "z.boolean()"
	case ir.KindDateTime:
		if d == inbound {
			return "z.string().transform((v) => new Date(v))"
		}
		return "z.date().transform((v) => v.toISOString())"
	case ir.KindBinary:
		return "z.any()"
	case ir.KindAny:
		return "z.unknown()"
	case ir.KindNull:
		return "z.null()"
	case ir.KindArray:
		return "z.array(" + g.valueCodec(s.Items, d) + ")"
	case ir.KindMap:
		return "z.record(z.string(), " + g.valueCodec(s.AdditionalProperties, d) + ")"
	case ir.KindObject:
		return g.inlineObjectCodec(s.Fields, d)
	case ir.KindUnion:
		return g.unionCodec(s, d)
	case ir.KindAllOf:
		return g.inlineObjectCodec(g.flattenFields(s), d)
	default:
		return "z.unknown()"
	}
}

// inlineObjectCodec renders a nested (unnamed) object codec on a single line. Used
// for object-valued fields; named objects go through writeObjectCodec instead.
func (g *codecGen) inlineObjectCodec(fields []*ir.Field, d direction) string {
	if len(fields) == 0 {
		if d == outbound {
			return "z.object({}).strict()"
		}
		return "z.object({})"
	}
	var props, remap []string
	for _, f := range fields {
		props = append(props, fmt.Sprintf("%s: %s", g.objectKey(f, d), g.fieldValueCodec(f, d)))
		src := g.sourceAccess(f, d)
		tgt := g.targetKey(f, d)
		if f.Required {
			remap = append(remap, fmt.Sprintf("%s: %s", tgt, src))
		} else {
			remap = append(remap, fmt.Sprintf("...(%s !== undefined ? { %s: %s } : {})", src, tgt, src))
		}
	}
	obj := "z.object({ " + strings.Join(props, ", ") + " })"
	if d == outbound {
		obj += ".strict()"
	}
	return obj + ".transform((o) => ({ " + strings.Join(remap, ", ") + " }))"
}

// unionCodec renders a oneOf. A discriminated union tries each known variant in
// order, then a catch-all that admits an unrecognized tag; z.union returns the
// first branch that parses, so ordering (known before unknown) is what preserves
// forward compatibility. An untagged union is just its branches.
func (g *codecGen) unionCodec(s *ir.Schema, d direction) string {
	members := make([]string, 0, len(s.Variants)+1)
	for _, v := range s.Variants {
		members = append(members, g.valueCodec(v, d))
	}
	if s.Discriminator != nil {
		members = append(members, g.unknownVariantCodec(s.Discriminator.PropertyName, d))
	}
	return "z.union([" + strings.Join(members, ", ") + "])"
}

// unknownVariantCodec is the open branch of a discriminated union: any object with
// the discriminator present. passthrough keeps the unrecognized fields so a caller
// can still inspect them.
func (g *codecGen) unknownVariantCodec(tag string, d direction) string {
	return fmt.Sprintf("z.object({ %s: z.string() }).passthrough()", objKeyLiteral(tag))
}

// flattenFields resolves an allOf into a single flat field list, following refs to
// their named schemas. Codecs flatten (rather than intersect) so one object codec
// with one strict/strip policy covers the whole composition.
func (g *codecGen) flattenFields(s *ir.Schema) []*ir.Field {
	var out []*ir.Field
	var walk func(m *ir.Schema)
	walk = func(m *ir.Schema) {
		switch m.Kind {
		case ir.KindObject:
			out = append(out, m.Fields...)
		case ir.KindAllOf:
			for _, sub := range m.AllOf {
				walk(sub)
			}
		case ir.KindRef:
			if target, ok := g.byName[m.Ref]; ok {
				walk(target)
			}
		}
	}
	for _, m := range s.AllOf {
		walk(m)
	}
	return out
}

func wrapNullableCodec(expr string, nullable bool) string {
	if !nullable {
		return expr
	}
	return expr + ".nullable()"
}

// memberAccess reads key off obj, using dot notation for safe identifiers and
// bracket notation otherwise.
func memberAccess(obj, key string) string {
	if isSafeIdent(key) {
		return obj + "." + key
	}
	return obj + "[" + quote(key) + "]"
}

// objKeyLiteral renders an object literal key, quoting when it is not a safe
// identifier.
func objKeyLiteral(key string) string {
	if isSafeIdent(key) {
		return key
	}
	return quote(key)
}
