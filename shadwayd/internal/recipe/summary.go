package recipe

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
)

// WriteFact is the safety answer of one write, as a published revision records
// it. It is what the gateway, the approval card, and the dashboard's policy
// badge read: the node's own effect, not the recipe's as a whole.
type WriteFact struct {
	Node         string      `json:"node"`
	Type         NodeType    `json:"type"`
	Connector    string      `json:"connector,omitempty"`
	Object       string      `json:"object,omitempty"`
	Effect       Effect      `json:"effect"`
	EffectType   EffectType  `json:"effect_type,omitempty"`
	Idempotency  Idempotency `json:"idempotency"`
	VerifiedBy   []string    `json:"verified_by"`
	UndoneBy     string      `json:"undone_by,omitempty"`
	SpendBearing bool        `json:"spend_bearing,omitempty"`
}

// Summary is what a valid graph means for the capability that publishes it:
// the inputs it takes, the values it returns, its overall effect, and the
// safety facts of every write.
type Summary struct {
	Kind       Kind         `json:"kind"`
	Inputs     []Field      `json:"inputs"`
	Outputs    []Field      `json:"outputs"`
	Effect     Effect       `json:"effect"`
	Writes     []WriteFact  `json:"writes"`
	Trigger    *TriggerSpec `json:"trigger,omitempty"`
	Connectors []string     `json:"connectors"`
}

// Summarize derives the summary of a graph. It assumes the graph validated;
// on an invalid graph it still returns its best reading, never an error.
func Summarize(kind Kind, g Graph) Summary {
	s := Summary{Kind: kind, Effect: EffectRead}
	verifiers := map[string][]string{}
	undoers := map[string]string{}
	connectors := map[string]bool{}
	outputs := map[string]FieldType{}
	for _, n := range g.Nodes {
		switch n.Type {
		case NodeVerify:
			verifiers[n.Target] = append(verifiers[n.Target], n.ID)
		case NodeUndo:
			undoers[n.Target] = n.ID
		case NodeInputs:
			s.Inputs = append([]Field(nil), n.Fields...)
		case NodeTrigger:
			if n.Trigger != nil {
				t := *n.Trigger
				s.Trigger = &t
				if t.Connector != "" {
					connectors[t.Connector] = true
				}
			}
		}
		if n.Connector != nil && n.Connector.Connector != "" {
			connectors[n.Connector.Connector] = true
		}
	}
	// Output types come from a validator pass, so formulas are typed exactly
	// as validation typed them.
	v := &validator{kind: kind, g: g, byID: map[string]Node{}}
	if v.structure() {
		if entry, ok := v.entry(); ok && v.acyclic() {
			v.reachability(entry)
			v.loops()
			v.types()
		}
	}
	for _, n := range g.Nodes {
		if n.Type == NodeOutput {
			env := v.scope(n.ID)
			for _, key := range sortedKeys(n.Values) {
				t := TypeAny
				if e, err := ParseExpr(n.Values[key]); err == nil {
					if got, err := e.Check(env); err == nil && got != TypeNull {
						t = got
					}
				}
				if prev, ok := outputs[key]; ok && prev != t {
					t = TypeAny
				}
				outputs[key] = t
			}
		}
		if !n.IsWrite() {
			continue
		}
		fact := WriteFact{
			Node: n.ID, Type: n.Type, Effect: n.WriteEffect(), EffectType: n.Effect(),
			VerifiedBy: append([]string{}, verifiers[n.ID]...), UndoneBy: undoers[n.ID],
		}
		if n.Connector != nil {
			fact.Connector, fact.Object = n.Connector.Connector, n.Connector.Object
		}
		if n.Write != nil {
			fact.Idempotency = n.Write.Idempotency
			fact.SpendBearing = n.Write.Amount != ""
		}
		s.Writes = append(s.Writes, fact)
		if fact.Idempotency == "" && n.Type == NodeUseWebsite {
			fact.Idempotency = IdemStoreClaimed
		}
		if fact.Effect == EffectIrreversible || s.Effect == EffectRead {
			s.Effect = fact.Effect
		}
	}
	for _, key := range sortedFieldKeys(outputs) {
		s.Outputs = append(s.Outputs, Field{Name: key, Type: outputs[key]})
	}
	for c := range connectors {
		s.Connectors = append(s.Connectors, c)
	}
	slices.Sort(s.Connectors)
	slices.SortFunc(s.Writes, func(a, b WriteFact) int { return cmp.Compare(a.Node, b.Node) })
	return s
}

// InputSchema renders the inputs as the JSON Schema a capability revision
// stores, so an agent granted the action sees the same contract a built-in
// action's vocabulary renders.
func (s Summary) InputSchema() ([]byte, error) { return fieldsSchema(s.Inputs, true) }

// OutputSchema renders the returned values as a JSON Schema.
func (s Summary) OutputSchema() ([]byte, error) { return fieldsSchema(s.Outputs, false) }

func fieldsSchema(fs []Field, closed bool) ([]byte, error) {
	props := make(map[string]any, len(fs))
	required := []string{}
	for _, f := range fs {
		prop := jsonSchemaType(f.Type)
		if f.Description != "" {
			prop["description"] = f.Description
		}
		props[f.Name] = prop
		if f.Required {
			required = append(required, f.Name)
		}
	}
	slices.Sort(required)
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	if closed {
		schema["additionalProperties"] = false
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("recipe: encode schema: %w", err)
	}
	return raw, nil
}

func jsonSchemaType(t FieldType) map[string]any {
	switch t {
	case TypeText:
		return map[string]any{"type": "string"}
	case TypeNumber:
		return map[string]any{"type": "number"}
	case TypeBoolean:
		return map[string]any{"type": "boolean"}
	case TypeDate:
		return map[string]any{"type": "string", "format": "date-time"}
	case TypeList:
		return map[string]any{"type": "array"}
	case TypeRecord:
		return map[string]any{"type": "object"}
	default:
		return map[string]any{}
	}
}

func sortedFieldKeys(m map[string]FieldType) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
