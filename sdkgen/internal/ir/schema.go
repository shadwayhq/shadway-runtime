package ir

import (
	"fmt"
	"strings"

	"github.com/pb33f/libopenapi/datamodel/high/base"
	yaml "go.yaml.in/yaml/v4"
)

// convertProxy turns a schema proxy into IR. A $ref becomes a KindRef pointing at
// the named component; the referent is converted on its own when the components
// map is walked, so the graph is built once with no infinite recursion.
func convertProxy(sp *base.SchemaProxy) (*Schema, error) {
	if sp == nil {
		return nil, fmt.Errorf("nil schema proxy")
	}
	if sp.IsReference() {
		return &Schema{Kind: KindRef, Ref: refName(sp.GetReference())}, nil
	}
	s := sp.Schema()
	if s == nil {
		return nil, fmt.Errorf("schema proxy did not resolve")
	}
	return convertSchema(s)
}

// convertSchema is the capability matrix in code: every shape the contract may
// use is handled explicitly, and anything else is a hard error rather than a
// silent `any`. See CAPABILITY_MATRIX.md.
func convertSchema(s *base.Schema) (*Schema, error) {
	if err := rejectUnsupported(s); err != nil {
		return nil, err
	}

	// oneOf covers three contract shapes, told apart by branch structure:
	// a nullable wrapper, a tagged union, or an untagged union.
	if len(s.OneOf) > 0 {
		return convertOneOf(s)
	}
	// allOf is composition, preserved for the renderer to extend or flatten.
	if len(s.AllOf) > 0 {
		return convertAllOf(s)
	}

	types, nullable := splitNull(s.Type)
	switch len(types) {
	case 0:
		// A typeless schema is an object when it carries properties or an
		// additionalProperties map. A truly empty schema ({} or description-only)
		// is the contract's way of saying "any JSON value", e.g. an action
		// parameter or `items: {}`.
		switch {
		case hasProperties(s) || isMap(s):
			return convertObject(s, nullable)
		default:
			return &Schema{Kind: KindAny, Nullable: nullable, Description: s.Description}, nil
		}
	case 1:
		// handled below
	default:
		return nil, fmt.Errorf("multi-type schema %v is unsupported (only [T, 'null'])", s.Type)
	}

	switch types[0] {
	case "object":
		return convertObject(s, nullable)
	case "array":
		return convertArray(s, nullable)
	case "string":
		return convertString(s, nullable)
	case "integer":
		return &Schema{Kind: KindInteger, Format: s.Format, Nullable: nullable, Description: s.Description, Validation: validationOf(s)}, nil
	case "number":
		return &Schema{Kind: KindNumber, Nullable: nullable, Description: s.Description, Validation: validationOf(s)}, nil
	case "boolean":
		return &Schema{Kind: KindBoolean, Nullable: nullable, Description: s.Description}, nil
	default:
		return nil, fmt.Errorf("unsupported type %q", types[0])
	}
}

// rejectUnsupported fails on JSON Schema constructs the generator deliberately
// does not model. Catching them here keeps the generator small: a contributor
// who reaches for one gets a clear error instead of a broken SDK.
func rejectUnsupported(s *base.Schema) error {
	if s.Nullable != nil && *s.Nullable {
		return fmt.Errorf("the `nullable` keyword is unsupported; express null with type: [T, 'null']")
	}
	switch {
	case len(s.AnyOf) > 0:
		return fmt.Errorf("`anyOf` is unsupported; use a discriminated oneOf, or oneOf [schema, {type: 'null'}] for nullability")
	case s.Not != nil:
		return fmt.Errorf("`not` is unsupported")
	case s.If != nil || s.Then != nil || s.Else != nil:
		return fmt.Errorf("`if`/`then`/`else` is unsupported")
	case s.Contains != nil:
		return fmt.Errorf("`contains` is unsupported")
	case len(s.PrefixItems) > 0:
		return fmt.Errorf("tuple validation via `prefixItems` is unsupported")
	case s.PatternProperties != nil && s.PatternProperties.Len() > 0:
		return fmt.Errorf("`patternProperties` is unsupported")
	case s.DependentSchemas != nil && s.DependentSchemas.Len() > 0:
		return fmt.Errorf("`dependentSchemas` is unsupported")
	}
	return nil
}

// convertOneOf resolves the three oneOf shapes the contract uses. A null branch
// contributes nullability. What remains is: one branch (a nullable wrapper), a
// discriminated union (tagged by a property), or an untagged union whose branches
// are distinguishable by JSON base kind — the expandable ID-or-object pattern.
func convertOneOf(s *base.Schema) (*Schema, error) {
	var nonNull []*base.SchemaProxy
	nullable := false
	for _, b := range s.OneOf {
		if isNullBranch(b) {
			nullable = true
			continue
		}
		nonNull = append(nonNull, b)
	}
	switch len(nonNull) {
	case 0:
		return nil, fmt.Errorf("oneOf has no non-null branch")
	case 1:
		wrapped, err := convertProxy(nonNull[0])
		if err != nil {
			return nil, err
		}
		wrapped.Nullable = nullable
		return wrapped, nil
	}

	u := &Schema{Kind: KindUnion, Nullable: nullable, Description: s.Description}
	for _, b := range nonNull {
		vs, err := convertProxy(b)
		if err != nil {
			return nil, err
		}
		u.Variants = append(u.Variants, vs)
	}
	if s.Discriminator != nil {
		u.Discriminator = discriminatorOf(s.Discriminator)
		return u, nil
	}
	if err := validateUntaggedUnion(nonNull); err != nil {
		return nil, err
	}
	return u, nil
}

func isNullBranch(sp *base.SchemaProxy) bool {
	if sp == nil || sp.IsReference() {
		return false
	}
	s := sp.Schema()
	return s != nil && len(s.Type) == 1 && s.Type[0] == "null"
}

func discriminatorOf(d *base.Discriminator) *Discriminator {
	out := &Discriminator{PropertyName: d.PropertyName, Mapping: map[string]string{}}
	if d.Mapping != nil {
		for tag, ref := range d.Mapping.FromOldest() {
			out.Mapping[tag] = refName(ref)
		}
	}
	return out
}

// validateUntaggedUnion enforces that an untagged union is decodable without a
// tag. Two shapes qualify: branches with mutually distinct JSON base kinds (the
// wire value's type selects the branch, e.g. a string ID vs an object), or
// branches that are all strings (a string value union like EventType | "*").
func validateUntaggedUnion(branches []*base.SchemaProxy) error {
	kinds := make([]string, 0, len(branches))
	allStrings := true
	for _, b := range branches {
		kind, err := baseKind(b)
		if err != nil {
			return err
		}
		if kind != "string" {
			allStrings = false
		}
		kinds = append(kinds, kind)
	}
	if allStrings {
		return nil
	}
	seen := map[string]bool{}
	for _, kind := range kinds {
		if seen[kind] {
			return fmt.Errorf("untagged oneOf has two %s branches; it needs a discriminator", kind)
		}
		seen[kind] = true
	}
	return nil
}

// baseKind reports the coarse JSON type of a branch (resolving a ref) so an
// untagged union can be dispatched.
func baseKind(sp *base.SchemaProxy) (string, error) {
	s := sp.Schema()
	if s == nil {
		return "", fmt.Errorf("union branch did not resolve")
	}
	types, _ := splitNull(s.Type)
	if len(types) == 1 {
		return types[0], nil
	}
	if hasProperties(s) || isMap(s) {
		return "object", nil
	}
	return "", fmt.Errorf("untagged union branch has no distinguishable JSON type")
}

func convertAllOf(s *base.Schema) (*Schema, error) {
	c := &Schema{Kind: KindAllOf, Description: s.Description}
	for _, m := range s.AllOf {
		ms, err := convertProxy(m)
		if err != nil {
			return nil, err
		}
		c.AllOf = append(c.AllOf, ms)
	}
	return c, nil
}

func convertObject(s *base.Schema, nullable bool) (*Schema, error) {
	if val, ok, err := mapValueSchema(s); err != nil {
		return nil, err
	} else if ok {
		return &Schema{Kind: KindMap, AdditionalProperties: val, Nullable: nullable, Description: s.Description}, nil
	}
	obj := &Schema{Kind: KindObject, Nullable: nullable, Description: s.Description}
	required := stringSet(s.Required)
	if s.Properties != nil {
		for name, prop := range s.Properties.FromOldest() {
			fs, err := convertProxy(prop)
			if err != nil {
				return nil, fmt.Errorf("property %q: %w", name, err)
			}
			field := &Field{Name: name, Schema: fs, Required: required[name]}
			if resolved := prop.Schema(); resolved != nil {
				field.ReadOnly = boolValue(resolved.ReadOnly)
				field.WriteOnly = boolValue(resolved.WriteOnly)
				field.Description = resolved.Description
			}
			obj.Fields = append(obj.Fields, field)
		}
	}
	return obj, nil
}

func convertArray(s *base.Schema, nullable bool) (*Schema, error) {
	if s.Items == nil || !s.Items.IsA() {
		return nil, fmt.Errorf("array without an item schema is unsupported")
	}
	items, err := convertProxy(s.Items.A)
	if err != nil {
		return nil, err
	}
	return &Schema{Kind: KindArray, Items: items, Nullable: nullable, Description: s.Description, Validation: validationOf(s)}, nil
}

func convertString(s *base.Schema, nullable bool) (*Schema, error) {
	switch s.Format {
	case "date-time":
		return &Schema{Kind: KindDateTime, Format: s.Format, Nullable: nullable, Description: s.Description}, nil
	case "date":
		return &Schema{Kind: KindDate, Format: s.Format, Nullable: nullable, Description: s.Description}, nil
	case "binary":
		return &Schema{Kind: KindBinary, Format: s.Format, Nullable: nullable, Description: s.Description}, nil
	}
	if s.Const != nil {
		v, err := nodeString(s.Const)
		if err != nil {
			return nil, fmt.Errorf("const value: %w", err)
		}
		return &Schema{Kind: KindConst, Const: v, Nullable: nullable, Description: s.Description}, nil
	}
	if len(s.Enum) > 0 {
		values, err := enumStrings(s.Enum)
		if err != nil {
			return nil, err
		}
		return &Schema{Kind: KindEnum, EnumValues: values, Nullable: nullable, Description: s.Description}, nil
	}
	return &Schema{Kind: KindString, Format: s.Format, Nullable: nullable, Description: s.Description, Validation: validationOf(s)}, nil
}

// Helpers.

func refName(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// splitNull separates a JSON Schema type list into the concrete types and a
// nullability flag, so type: [string, 'null'] becomes ("string", nullable=true).
func splitNull(types []string) ([]string, bool) {
	out := make([]string, 0, len(types))
	nullable := false
	for _, t := range types {
		if t == "null" {
			nullable = true
			continue
		}
		out = append(out, t)
	}
	return out, nullable
}

func hasProperties(s *base.Schema) bool {
	return s.Properties != nil && s.Properties.Len() > 0
}

func isMap(s *base.Schema) bool {
	_, ok, err := mapValueSchema(s)
	return err == nil && ok
}

// mapValueSchema reports whether s is a string-keyed map and, if so, the schema of
// its values. A map is an object with no declared properties whose
// additionalProperties is a schema (the value type) or the boolean true (any JSON
// value). additionalProperties:false, or its absence, is a plain object.
func mapValueSchema(s *base.Schema) (*Schema, bool, error) {
	if hasProperties(s) || s.AdditionalProperties == nil {
		return nil, false, nil
	}
	ap := s.AdditionalProperties
	if ap.IsA() {
		val, err := convertProxy(ap.A)
		if err != nil {
			return nil, false, err
		}
		return val, true, nil
	}
	if ap.IsB() && ap.B {
		return &Schema{Kind: KindAny}, true, nil
	}
	return nil, false, nil
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}

func boolValue(p *bool) bool {
	return p != nil && *p
}

func nodeString(n *yaml.Node) (string, error) {
	var v string
	if err := n.Decode(&v); err != nil {
		return "", err
	}
	return v, nil
}

func enumStrings(nodes []*yaml.Node) ([]string, error) {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		v, err := nodeString(n)
		if err != nil {
			return nil, fmt.Errorf("enum value: %w", err)
		}
		out = append(out, v)
	}
	return out, nil
}

func validationOf(s *base.Schema) Validation {
	v := Validation{Pattern: s.Pattern}
	if s.MinLength != nil {
		v.MinLength = intPtr(*s.MinLength)
	}
	if s.MaxLength != nil {
		v.MaxLength = intPtr(*s.MaxLength)
	}
	if s.MinItems != nil {
		v.MinItems = intPtr(*s.MinItems)
	}
	if s.MaxItems != nil {
		v.MaxItems = intPtr(*s.MaxItems)
	}
	if s.Minimum != nil {
		m := *s.Minimum
		v.Minimum = &m
	}
	if s.Maximum != nil {
		m := *s.Maximum
		v.Maximum = &m
	}
	return v
}

func intPtr(v int64) *int {
	i := int(v)
	return &i
}
