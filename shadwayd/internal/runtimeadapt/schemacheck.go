package runtimeadapt

import (
	"encoding/json"
	"math"
	"sort"
)

// schemaViolations validates decoded params against a tool's pinned JSON Schema
// and returns the offending param keys, sorted, or nil when the params conform.
//
// It is deliberately a small, closed check over exactly the subset the capability
// catalog emits (service.jsonSchema / propertySchema): type, required, enum,
// minimum, maximum, maxLength, maxItems, and additionalProperties:false. It is
// not a general JSON Schema engine — its only job is to agree with what the
// catalog generates and with [shadway.Vocabulary.Validate], so a proposal with
// the wrong params for its tool is refused before it can become an action.
//
// An empty or unreadable schema yields no violations: with nothing reliable to
// validate against, the proposal is not the party at fault, and the downstream
// channel still validates against the registered vocabulary as defense in depth.
func schemaViolations(rawSchema []byte, params map[string]any) []string {
	if len(rawSchema) == 0 {
		return nil
	}
	var schema struct {
		Properties map[string]propSchema `json:"properties"`
		Required   []string              `json:"required"`
	}
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		return nil
	}

	bad := make(map[string]struct{})
	for _, key := range schema.Required {
		if _, ok := params[key]; !ok {
			bad[key] = struct{}{}
		}
	}
	for key, val := range params {
		prop, declared := schema.Properties[key]
		if !declared {
			bad[key] = struct{}{} // additionalProperties:false — an undeclared key
			continue
		}
		if !prop.accepts(val) {
			bad[key] = struct{}{}
		}
	}
	if len(bad) == 0 {
		return nil
	}
	out := make([]string, 0, len(bad))
	for k := range bad {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// propSchema is the fragment the catalog emits for one property. Only the fields
// this check enforces are decoded.
type propSchema struct {
	Type      string    `json:"type"`
	Items     *propItem `json:"items"`
	Enum      []string  `json:"enum"`
	Minimum   *float64  `json:"minimum"`
	Maximum   *float64  `json:"maximum"`
	MaxLength *int      `json:"maxLength"`
	MaxItems  *int      `json:"maxItems"`
}

type propItem struct {
	Type string `json:"type"`
}

// accepts reports whether a decoded param value conforms to this property. Values
// arrive JSON-decoded (numbers as float64, arrays as []any), and Go callers may
// pass []string for a list; both are accepted.
func (p propSchema) accepts(val any) bool {
	switch p.Type {
	case "string":
		s, ok := val.(string)
		if !ok {
			return false
		}
		if p.MaxLength != nil && len([]rune(s)) > *p.MaxLength {
			return false
		}
		if len(p.Enum) > 0 && !contains(p.Enum, s) {
			return false
		}
		return true
	case "integer":
		f, ok := asFloat(val)
		if !ok || f != math.Trunc(f) {
			return false
		}
		return p.withinRange(f)
	case "number":
		f, ok := asFloat(val)
		if !ok {
			return false
		}
		return p.withinRange(f)
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "array":
		return p.acceptsArray(val)
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true // a type this check does not model: do not reject on it
	}
}

func (p propSchema) withinRange(f float64) bool {
	if p.Minimum != nil && f < *p.Minimum {
		return false
	}
	if p.Maximum != nil && f > *p.Maximum {
		return false
	}
	return true
}

func (p propSchema) acceptsArray(val any) bool {
	var n int
	var itemOK func() bool
	switch arr := val.(type) {
	case []any:
		n = len(arr)
		itemOK = func() bool {
			if p.Items == nil {
				return true
			}
			for _, it := range arr {
				if !itemAccepts(p.Items.Type, it) {
					return false
				}
			}
			return true
		}
	case []string:
		n = len(arr)
		itemOK = func() bool { return p.Items == nil || p.Items.Type == "string" }
	default:
		return false
	}
	if p.MaxItems != nil && n > *p.MaxItems {
		return false
	}
	return itemOK()
}

func itemAccepts(typ string, val any) bool {
	switch typ {
	case "string":
		_, ok := val.(string)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true
	}
}

func asFloat(val any) (float64, bool) {
	switch n := val.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}
