package typescript

import "github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"

// renderModels emits models.ts: one public TypeScript type per named component
// schema, in contract declaration order. Wire names become camelCase, timestamps
// become Date, enums and discriminators stay forward-compatible. Because the
// contract splits input and output into distinct schemas, each schema maps to a
// single type; no input/output variant machinery is needed.
func renderModels(api *ir.API) string {
	s := newSrc()
	for _, schema := range api.Schemas {
		s.blank()
		writeNamedType(s, schema)
	}
	return s.String()
}

func writeNamedType(s *src, schema *ir.Schema) {
	s.doc(schema.Description)
	switch {
	case schema.Kind == ir.KindObject && !schema.Nullable:
		writeInterface(s, schema)
	case schema.Kind == ir.KindUnion && schema.Discriminator != nil:
		writeOpenUnion(s, schema)
	default:
		s.linef("export type %s = %s;", schema.Name, typeExpr(schema))
	}
}

func writeInterface(s *src, schema *ir.Schema) {
	if len(schema.Fields) == 0 {
		s.linef("export type %s = Record<string, never>;", schema.Name)
		return
	}
	s.linef("export interface %s {", schema.Name)
	s.push()
	for _, f := range schema.Fields {
		s.doc(f.Description)
		s.linef("%s;", fieldSignature(f))
	}
	s.pop()
	s.line("}")
}

// writeOpenUnion emits a discriminated union as a Known/Unknown pair. Splitting
// the known variants into their own alias lets the hand-written layer expose an
// isKnownX() guard that narrows X to KnownX, while X itself stays open to server
// values this SDK version has never heard of.
func writeOpenUnion(s *src, schema *ir.Schema) {
	known := "Known" + schema.Name
	unknown := "Unknown" + schema.Name
	s.linef("export type %s = %s | %s;", schema.Name, known, unknown)
	s.blank()
	s.linef("export type %s =", known)
	s.push()
	for i, v := range schema.Variants {
		term := ""
		if i == len(schema.Variants)-1 {
			term = ";"
		}
		s.linef("| %s%s", typeExpr(v), term)
	}
	s.pop()
	s.blank()
	s.linef("// A %s tag this SDK version does not recognize. The discriminator is", schema.Name)
	s.line("// typed `string & {}` so it never collapses the known literal tags above.")
	s.linef("export interface %s {", unknown)
	s.push()
	s.linef("%s: string & {};", propName(schema.Discriminator.PropertyName))
	s.line("[key: string]: unknown;")
	s.pop()
	s.line("}")
}
