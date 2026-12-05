package recipe

// typeScope is the type environment a formula checks against: the outputs of
// the steps that precede it. hidden lists outputs the scope may not read even
// though their step precedes it (a loop's item, after the loop ends).
type typeScope struct {
	outputs map[string]map[string]FieldType
	items   map[string]map[string]FieldType
	hidden  map[string]map[string]bool
	// open lists the steps whose outputs may hold any name: a look-up of an
	// object whose fields come from the account.
	open map[string]bool
}

var _ TypeEnv = (*typeScope)(nil)

// LookupType resolves "step.field" (and "loop.item.field") to a type. A bare
// step id is its whole output record; a path below a record or any value is
// any, because its interior is not described.
func (s *typeScope) LookupType(path []string) (FieldType, bool) {
	if s == nil || len(path) == 0 {
		return "", false
	}
	outs, ok := s.outputs[path[0]]
	if !ok {
		return "", false
	}
	if len(path) == 1 {
		return TypeRecord, true
	}
	if s.hidden[path[0]][path[1]] {
		return "", false
	}
	t, ok := outs[path[1]]
	if !ok {
		if s.open[path[0]] {
			return TypeAny, true
		}
		return "", false
	}
	if len(path) == 2 {
		return t, true
	}
	if path[1] == "item" {
		if items, ok := s.items[path[0]]; ok {
			sub, ok := items[path[2]]
			if !ok {
				return "", false
			}
			if len(path) == 3 {
				return sub, true
			}
			return deeper(sub)
		}
	}
	return deeper(t)
}

// deeper types a path that reaches below a value: records and any values have
// undescribed interiors; scalars and lists have none.
func deeper(t FieldType) (FieldType, bool) {
	if t == TypeRecord || t == TypeAny {
		return TypeAny, true
	}
	return "", false
}

// fieldTypes maps declared fields to their types.
func fieldTypes(fs []Field) map[string]FieldType {
	out := make(map[string]FieldType, len(fs))
	for _, f := range fs {
		if f.Type.Valid() {
			out[f.Name] = f.Type
		}
	}
	return out
}

// outputTypes is what a step produces for downstream formulas. Declared
// fields come first; each step type adds the values it always yields, without
// overriding a field the builder declared under the same name.
func outputTypes(n Node, env TypeEnv) map[string]FieldType {
	out := fieldTypes(n.Fields)
	add := func(name string, t FieldType) {
		if _, declared := out[name]; !declared {
			out[name] = t
		}
	}
	switch n.Type {
	case NodeLookUp:
		add("found", TypeBoolean)
		add("count", TypeNumber)
		add("records", TypeList)
	case NodeCreate, NodeUpdate:
		add("id", TypeText)
	case NodeCallAPI:
		add("status", TypeNumber)
		add("body", TypeAny)
	case NodeUseWebsite:
		add("summary", TypeText)
	case NodeUseAction:
		add("summary", TypeText)
	case NodeMap:
		for _, key := range sortedKeys(n.Values) {
			t := TypeAny
			if e, err := ParseExpr(n.Values[key]); err == nil {
				if got, err := e.Check(env); err == nil {
					t = got
				}
			}
			if t == TypeNull {
				t = TypeAny
			}
			out[key] = t
		}
	case NodeForEach:
		out = map[string]FieldType{"item": TypeAny, "index": TypeNumber, "count": TypeNumber}
		if len(n.Fields) > 0 {
			out["item"] = TypeRecord
		}
	case NodeVerify:
		add("verified", TypeBoolean)
		add("observed", TypeRecord)
	}
	return out
}
