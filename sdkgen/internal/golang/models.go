package golang

import (
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime/sdkgen/internal/ir"
)

// modelGen carries the by-name schema index every renderer step needs to resolve a
// $ref while flattening compositions or a union's variants.
type modelGen struct {
	byName map[string]*ir.Schema
	// skip holds schema names represented by another type (the variant schemas of a
	// discriminated union collapse into that union's single Go type).
	skip map[string]bool
}

// renderModels emits the model declarations: one Go type per named component schema
// in contract order, plus the special union machinery. It returns the declaration
// body; goFile adds the header, package clause, and imports.
func renderModels(api *ir.API) string {
	g := &modelGen{byName: map[string]*ir.Schema{}, skip: map[string]bool{}}
	for _, s := range api.Schemas {
		g.byName[s.Name] = s
	}
	// A discriminated union subsumes its variant schemas, so those are not emitted as
	// standalone types; their shared payload structs still are.
	for _, s := range api.Schemas {
		if s.Kind == ir.KindUnion && s.Discriminator != nil {
			for _, v := range s.Variants {
				if v.Kind == ir.KindRef {
					g.skip[v.Ref] = true
				}
			}
		}
	}

	b := &builder{}
	for _, s := range api.Schemas {
		if g.skip[s.Name] {
			continue
		}
		b.blank()
		g.writeNamedType(b, s)
	}
	return b.String()
}

func (g *modelGen) writeNamedType(b *builder, s *ir.Schema) {
	b.doc(s.Description)
	switch {
	case s.Kind == ir.KindObject:
		g.writeStruct(b, s.Name, s.Fields)
	case s.Kind == ir.KindAllOf:
		g.writeStruct(b, s.Name, flattenAllOf(g.byName, s))
	case s.Kind == ir.KindEnum:
		g.writeEnum(b, s)
	case s.Kind == ir.KindUnion && s.Discriminator != nil:
		g.writeDiscriminatedUnion(b, s)
	case s.Kind == ir.KindUnion:
		g.writeUntaggedUnion(b, s)
	default:
		// A scalar, ref, array, or map wrapper: a Go type alias to the underlying
		// value type keeps the named type interchangeable with its base, matching the
		// contract's intent (e.g. type MandateID = string).
		b.linef("type %s = %s", s.Name, valueType(s))
	}
}

func (g *modelGen) writeStruct(b *builder, name string, fields []*ir.Field) {
	if len(fields) == 0 {
		b.linef("type %s struct{}", name)
		return
	}
	b.linef("type %s struct {", name)
	for _, f := range fields {
		b.doc(f.Description)
		b.linef("%s %s %s", exportedName(f.Name), fieldType(f), jsonTag(f))
	}
	b.line("}")
}

// writeEnum emits an open string enum: a defined string type plus one constant per
// known value. The type stays assignable from any string, so a server value this SDK
// version has never seen still decodes without error.
func (g *modelGen) writeEnum(b *builder, s *ir.Schema) {
	b.linef("type %s string", s.Name)
	if len(s.EnumValues) == 0 {
		return
	}
	b.blank()
	b.line("const (")
	for _, v := range s.EnumValues {
		b.linef("%s %s = %s", enumConstName(s.Name, v), s.Name, goString(v))
	}
	b.line(")")
}

// writeDiscriminatedUnion emits a tagged union (the Event family) as one struct. The
// fields common to every variant are inlined through an embedded envelope; the field
// whose type varies by tag becomes a payload interface, dispatched in UnmarshalJSON.
// An unrecognized tag keeps the raw payload instead of failing, so a newer server
// event never breaks an older SDK.
func (g *modelGen) writeDiscriminatedUnion(b *builder, s *ir.Schema) {
	u, err := analyzeUnion(g.byName, s)
	if err != nil {
		// The renderer only supports the single-payload union shape the contract uses.
		// Surfacing this as generated source keeps the failure loud and local.
		b.linef("// unsupported union %s: %s", s.Name, err)
		return
	}

	envelope := unexport(s.Name) + "Envelope"
	iface := s.Name + "Data"

	// The payload interface and its implementors.
	b.linef("// %s is the payload carried by a known %s, selected by %s.%s.",
		iface, s.Name, s.Name, exportedName(u.discField))
	b.linef("type %s interface { is%s() }", iface, iface)
	b.blank()
	for _, pt := range u.payloadTypes {
		b.linef("func (*%s) is%s() {}", pt, iface)
	}
	b.blank()

	// The shared envelope, embedded so its fields (id, sequence, ...) promote onto the
	// union and marshal inline.
	b.linef("type %s struct {", envelope)
	for _, f := range u.common {
		b.doc(f.Description)
		b.linef("%s %s %s", exportedName(f.Name), fieldType(f), jsonTag(f))
	}
	b.linef("%s %s `json:%s`", exportedName(u.discField), u.discType, goString(u.discField))
	b.line("}")
	b.blank()

	// The union type.
	b.linef("type %s struct {", s.Name)
	b.line(envelope)
	b.linef("%s %s `json:%s`", u.payloadGoName, iface, goString(u.payloadField+",omitempty"))
	b.line("// unknownData holds the payload of a tag this SDK version does not model.")
	b.line("unknownData json.RawMessage")
	b.line("}")
	b.blank()

	// IsKnown and access to an unmodeled payload.
	b.linef("// IsKnown reports whether this SDK version models this %s's %s.",
		s.Name, u.discField)
	b.linef("func (e %s) IsKnown() bool { return known%sTypes[e.%s] }",
		s.Name, s.Name, exportedName(u.discField))
	b.blank()
	b.linef("// UnknownData returns the raw %s payload when %s is false, else nil.",
		u.payloadField, "IsKnown")
	b.linef("func (e %s) UnknownData() json.RawMessage { return e.unknownData }", s.Name)
	b.blank()

	// The set of tags this version recognizes.
	b.linef("var known%sTypes = map[%s]bool{", s.Name, u.discType)
	tags := make([]string, 0, len(s.Discriminator.Mapping))
	for tag := range s.Discriminator.Mapping {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	for _, tag := range tags {
		b.linef("%s: true,", goString(tag))
	}
	b.line("}")
	b.blank()

	// UnmarshalJSON reads the envelope, then the payload according to the tag.
	b.linef("func (e *%s) UnmarshalJSON(b []byte) error {", s.Name)
	b.linef("if err := json.Unmarshal(b, &e.%s); err != nil { return err }", envelope)
	b.line("var wrap struct {")
	b.linef("Data json.RawMessage `json:%s`", goString(u.payloadField))
	b.line("}")
	b.line("if err := json.Unmarshal(b, &wrap); err != nil { return err }")
	b.linef("switch e.%s {", exportedName(u.discField))
	for _, tag := range tags {
		variant := s.Discriminator.Mapping[tag]
		pt := u.variantPayload[variant]
		if pt == "" {
			b.linef("case %s:", goString(tag))
			b.line("// no payload for this tag")
			continue
		}
		b.linef("case %s:", goString(tag))
		b.linef("var d %s", pt)
		b.line("if len(wrap.Data) > 0 {")
		b.line("if err := json.Unmarshal(wrap.Data, &d); err != nil { return err }")
		b.line("}")
		b.linef("e.%s = &d", u.payloadGoName)
	}
	b.line("default:")
	b.line("e.unknownData = wrap.Data")
	b.line("}")
	b.line("return nil")
	b.line("}")
}

// unionInfo is the resolved shape of a discriminated union: the fields shared by
// every variant, the discriminator, and the varying payload field with its per-tag
// concrete types.
type unionInfo struct {
	common         []*ir.Field       // fields identical across every variant
	discField      string            // wire name of the discriminator, e.g. "type"
	discType       string            // Go type for the discriminator (an enum, or string)
	payloadField   string            // wire name of the varying field, e.g. "data"
	payloadGoName  string            // exported Go name of that field, e.g. "Data"
	payloadTypes   []string          // distinct concrete payload types, in stable order
	variantPayload map[string]string // variant schema name -> its payload type
}

// analyzeUnion resolves a discriminated union into a single-payload shape: fields
// common to all variants, the discriminator, and one field whose type varies. Any
// other shape is rejected so the generator fails loudly rather than emitting a type
// that silently drops data.
func analyzeUnion(byName map[string]*ir.Schema, s *ir.Schema) (*unionInfo, error) {
	disc := s.Discriminator.PropertyName
	var variants []unionVariant
	for _, v := range s.Variants {
		if v.Kind != ir.KindRef {
			return nil, errString("variant is not a named schema")
		}
		vs := byName[v.Ref]
		if vs == nil {
			return nil, errString("variant " + v.Ref + " not found")
		}
		fields := map[string]*ir.Field{}
		for _, f := range flattenAllOf(byName, vs) {
			fields[f.Name] = f
		}
		variants = append(variants, unionVariant{name: v.Ref, fields: fields})
	}
	if len(variants) == 0 {
		return nil, errString("union has no variants")
	}

	info := &unionInfo{discField: disc, variantPayload: map[string]string{}}

	// Common fields: present in every variant with an identical Go type, excluding the
	// discriminator. Order follows the first variant for determinism.
	for _, f := range flattenAllOf(byName, byName[s.Variants[0].Ref]) {
		if f.Name == disc {
			continue
		}
		if commonAcross(variants[0].fields[f.Name], variants, len(variants)) {
			info.common = append(info.common, f)
		}
	}
	commonNames := map[string]bool{disc: true}
	for _, f := range info.common {
		commonNames[f.Name] = true
	}

	// The payload field: the one non-common field name, shared across variants but with
	// a per-variant type. Anything more complex is unsupported.
	payloadName := ""
	seenPayload := map[string]string{}
	for _, vr := range variants {
		var extras []string
		for name := range vr.fields {
			if !commonNames[name] {
				extras = append(extras, name)
			}
		}
		switch len(extras) {
		case 0:
			// a variant with no payload is allowed; its tag decodes to a nil payload
		case 1:
			name := extras[0]
			if payloadName == "" {
				payloadName = name
			} else if payloadName != name {
				return nil, errString("variants disagree on the payload field name")
			}
			pt := baseType(vr.fields[name].Schema)
			seenPayload[vr.name] = pt
		default:
			return nil, errString("variant " + vr.name + " has more than one payload field")
		}
	}
	if payloadName == "" {
		return nil, errString("union has no varying payload field")
	}
	info.payloadField = payloadName
	info.payloadGoName = exportedName(payloadName)
	info.variantPayload = seenPayload

	// Distinct payload types in a stable order.
	seen := map[string]bool{}
	for _, tag := range sortedTags(s.Discriminator.Mapping) {
		if pt := seenPayload[s.Discriminator.Mapping[tag]]; pt != "" && !seen[pt] {
			seen[pt] = true
			info.payloadTypes = append(info.payloadTypes, pt)
		}
	}

	info.discType = discriminatorType(byName, s.Discriminator.Mapping)
	return info, nil
}

// discriminatorType picks the Go type for the discriminator field. When a named enum
// exists whose values are exactly the union's tags, that enum names the field so a
// caller can compare against its constants; otherwise the field is a plain string.
func discriminatorType(byName map[string]*ir.Schema, mapping map[string]string) string {
	tags := map[string]bool{}
	for tag := range mapping {
		tags[tag] = true
	}
	for name, s := range byName {
		if s.Kind != ir.KindEnum || len(s.EnumValues) != len(tags) {
			continue
		}
		all := true
		for _, v := range s.EnumValues {
			if !tags[v] {
				all = false
				break
			}
		}
		if all {
			return name
		}
	}
	return "string"
}

// writeUntaggedUnion emits a union with no discriminator. The id-or-object shape (a
// $ref to a string id, or the full object) becomes a struct with one pointer per
// branch and JSON dispatch by base kind; an all-strings union becomes a type alias.
func (g *modelGen) writeUntaggedUnion(b *builder, s *ir.Schema) {
	if g.allStringVariants(s) {
		t, _ := stringUnionType(s)
		b.linef("type %s = %s", s.Name, t)
		return
	}

	var stringVar, objectVar *ir.Schema
	for _, v := range s.Variants {
		if isStringKind(g.byName, v) {
			stringVar = v
		} else {
			objectVar = v
		}
	}
	if stringVar == nil || objectVar == nil {
		b.linef("// unsupported untagged union %s", s.Name)
		return
	}
	strField := unionBranchField(stringVar)
	objField := unionBranchField(objectVar)
	strType := baseType(stringVar)
	objType := baseType(objectVar)

	b.linef("type %s struct {", s.Name)
	b.linef("%s *%s", strField, strType)
	b.linef("%s *%s", objField, objType)
	b.line("}")
	b.blank()
	b.linef("func (u *%s) UnmarshalJSON(b []byte) error {", s.Name)
	b.linef("*u = %s{}", s.Name)
	b.line("trimmed := bytes.TrimSpace(b)")
	b.line(`if len(trimmed) == 0 || string(trimmed) == "null" { return nil }`)
	b.line("if trimmed[0] == '\"' {")
	b.linef("var v %s", strType)
	b.line("if err := json.Unmarshal(b, &v); err != nil { return err }")
	b.linef("u.%s = &v", strField)
	b.line("return nil")
	b.line("}")
	b.linef("var v %s", objType)
	b.line("if err := json.Unmarshal(b, &v); err != nil { return err }")
	b.linef("u.%s = &v", objField)
	b.line("return nil")
	b.line("}")
	b.blank()
	b.linef("func (u %s) MarshalJSON() ([]byte, error) {", s.Name)
	b.linef("if u.%s != nil { return json.Marshal(u.%s) }", objField, objField)
	b.linef("if u.%s != nil { return json.Marshal(u.%s) }", strField, strField)
	b.line(`return []byte("null"), nil`)
	b.line("}")
}

// unionBranchField names the struct field for one branch of an untagged union: "ID"
// for an id ref, otherwise the ref's own name.
func unionBranchField(v *ir.Schema) string {
	if v.Kind == ir.KindRef {
		if strings.HasSuffix(v.Ref, "ID") {
			return "ID"
		}
		return v.Ref
	}
	return "Value"
}

// allStringVariants reports whether every branch of an untagged union is a string
// (a bare string, a literal const, an enum, or a $ref resolving to one), which is
// the shape that renders as a type alias rather than an id-or-object struct.
func (g *modelGen) allStringVariants(s *ir.Schema) bool {
	if len(s.Variants) == 0 {
		return false
	}
	for _, v := range s.Variants {
		if !isStringKind(g.byName, v) {
			return false
		}
	}
	return true
}

func isStringKind(byName map[string]*ir.Schema, v *ir.Schema) bool {
	switch v.Kind {
	case ir.KindString, ir.KindConst, ir.KindEnum:
		return true
	case ir.KindRef:
		if target := byName[v.Ref]; target != nil {
			return target.Kind == ir.KindString || target.Kind == ir.KindEnum
		}
		return strings.HasSuffix(v.Ref, "ID")
	}
	return false
}

// flattenAllOf resolves an allOf (and any nested refs) into one ordered field list,
// so a composition renders as a single flat struct rather than embedded parts.
func flattenAllOf(byName map[string]*ir.Schema, s *ir.Schema) []*ir.Field {
	var out []*ir.Field
	seen := map[string]bool{}
	var walk func(m *ir.Schema)
	walk = func(m *ir.Schema) {
		switch m.Kind {
		case ir.KindObject:
			for _, f := range m.Fields {
				if !seen[f.Name] {
					seen[f.Name] = true
					out = append(out, f)
				}
			}
		case ir.KindAllOf:
			for _, sub := range m.AllOf {
				walk(sub)
			}
		case ir.KindRef:
			if byName != nil {
				if target := byName[m.Ref]; target != nil {
					walk(target)
				}
			}
		}
	}
	for _, m := range s.AllOf {
		walk(m)
	}
	return out
}

// unionVariant is one resolved variant of a discriminated union: its schema name and
// its flattened fields keyed by wire name.
type unionVariant struct {
	name   string
	fields map[string]*ir.Field
}

func commonAcross(f *ir.Field, variants []unionVariant, n int) bool {
	if f == nil {
		return false
	}
	want := fieldType(f)
	count := 0
	for _, vr := range variants {
		other, ok := vr.fields[f.Name]
		if ok && fieldType(other) == want {
			count++
		}
	}
	return count == n
}

func sortedTags(mapping map[string]string) []string {
	tags := make([]string, 0, len(mapping))
	for tag := range mapping {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

func unexport(name string) string {
	if name == "" {
		return name
	}
	return strings.ToLower(name[:1]) + name[1:]
}

type genError string

func (e genError) Error() string { return string(e) }

func errString(s string) error { return genError(s) }
