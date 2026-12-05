package recipebind

import (
	"fmt"
	"slices"
	"sort"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
)

// AppTool is an app's own operation offered to a job as a tool
// ("gmail.send"). It runs as a one-step action generated from the
// connector's manifest, so it takes the same path as any action: the effect
// guard and the job's reach, the connector's repeat safety, and a Verify step
// that reads a change back.
type AppTool struct {
	Name        string
	Description string
	Connector   string
	// Effect is what the tool does, from the manifest.
	Effect recipe.EffectType
	Graph  recipe.Graph
	// InputSchema is the tool's inputs as JSON Schema.
	InputSchema []byte
}

// The generated graph's step ids.
const (
	toolInputs = "inputs"
	toolStep   = "step"
	toolCheck  = "check"
	toolResult = "result"
)

// AppTools generates every tool the registry's available connectors name.
// A tool whose graph does not validate is a manifest bug; it is reported
// rather than offered.
func AppTools(reg connectors.Registry) (map[string]AppTool, error) {
	facts := Facts(reg)
	out := map[string]AppTool{}
	var errs []error
	for _, m := range reg.List() {
		if m.Status == connectors.StatusComingSoon {
			continue
		}
		for _, t := range m.Tools {
			tool, err := appTool(m, t, facts)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			out[tool.Name] = tool
		}
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("recipebind: app tools: %v", errs)
	}
	return out, nil
}

func appTool(m connectors.Manifest, t connectors.Tool, facts recipe.ConnectorFacts) (AppTool, error) {
	nodeType, ok := toolNodeTypes[t.Operation]
	if !ok {
		return AppTool{}, fmt.Errorf("%s: operation %q has no step", t.Name, t.Operation)
	}
	effect, ok := m.EffectOf(t.Object, t.Operation, t.Call)
	if !ok {
		return AppTool{}, fmt.Errorf("%s: the manifest does not offer its operation", t.Name)
	}
	var inputs, outputs []recipe.Field
	values, match := map[string]string{}, map[string]string{}
	for _, f := range m.FieldsOf(t.Object, t.Operation, t.Call) {
		field := recipe.Field{Name: f.Key, Type: fieldType(f.Type), Description: f.Description, Role: recipe.Role(roleOf(f.Role))}
		if f.ReadOnly {
			outputs = append(outputs, field)
			continue
		}
		field.Required = f.Required
		inputs = append(inputs, field)
		// The record an update or delete targets goes in Match; everything
		// else is a value. Both become the connector's own parameters.
		if f.Location && (nodeType == recipe.NodeUpdate || nodeType == recipe.NodeDelete) {
			match[f.Key] = toolInputs + "." + f.Key
			continue
		}
		values[f.Key] = toolInputs + "." + f.Key
	}
	step := recipe.Node{
		ID: toolStep, Type: nodeType, Values: values, Match: match, Fields: outputs,
		Connector: &recipe.ConnectorSpec{Connector: m.ID, Object: t.Object, Operation: t.Call},
	}
	g := recipe.Graph{
		Nodes: []recipe.Node{{ID: toolInputs, Type: recipe.NodeInputs, Fields: inputs}, step},
		Edges: []recipe.Edge{{From: toolInputs, To: toolStep}},
	}
	result := map[string]string{}
	switch {
	case nodeType == recipe.NodeLookUp:
		result["records"], result["count"] = toolStep+".records", toolStep+".count"
	case effect == connectors.EffectRead:
		result["body"] = toolStep + ".body"
	default:
		g.Nodes = append(g.Nodes, recipe.Node{ID: toolCheck, Type: recipe.NodeVerify, Target: toolStep})
		g.Edges = append(g.Edges, recipe.Edge{From: toolStep, To: toolCheck})
		result["verified"] = toolCheck + ".verified"
		if nodeType != recipe.NodeCallAPI {
			result["id"] = toolStep + ".id"
		}
		for _, f := range outputs {
			result[f.Name] = toolStep + "." + f.Name
		}
	}
	last := g.Nodes[len(g.Nodes)-1].ID
	g.Nodes = append(g.Nodes, recipe.Node{ID: toolResult, Type: recipe.NodeOutput, Values: result})
	g.Edges = append(g.Edges, recipe.Edge{From: last, To: toolResult})
	recipe.Stamp(&g, facts)

	if r := recipe.Validate(recipe.KindAction, g, recipe.Options{Facts: facts}); !r.OK() {
		return AppTool{}, fmt.Errorf("%s: generated graph is invalid: %+v", t.Name, r.Errors())
	}
	schema, err := recipe.Summarize(recipe.KindAction, g).InputSchema()
	if err != nil {
		return AppTool{}, fmt.Errorf("%s: %w", t.Name, err)
	}
	return AppTool{
		Name: t.Name, Description: t.Description, Connector: m.ID,
		Effect: recipe.EffectType(effect), Graph: g, InputSchema: schema,
	}, nil
}

var toolNodeTypes = map[string]recipe.NodeType{
	connectors.OpLookup: recipe.NodeLookUp,
	connectors.OpCreate: recipe.NodeCreate,
	connectors.OpUpdate: recipe.NodeUpdate,
	connectors.OpDelete: recipe.NodeDelete,
	connectors.OpCall:   recipe.NodeCallAPI,
}

// ToolsWithin lists the tools of the apps a job may change, and only those
// whose kind of change the job may make; reading is always allowed in an app
// the job may use. They are sorted by name so a wake's tool list is stable.
func ToolsWithin(tools map[string]AppTool, apps, effects []string) []AppTool {
	var out []AppTool
	for _, t := range tools {
		if !slices.Contains(apps, t.Connector) {
			continue
		}
		if t.Effect != recipe.EffectTypeRead && !slices.Contains(effects, string(t.Effect)) {
			continue
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
