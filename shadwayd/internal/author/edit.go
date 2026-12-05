package author

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// edit is a change to an action given as only what differs, so a one-line
// change costs the model a hundred tokens instead of the whole action again.
// Each step replaces the step with its id whole, or is added.
type edit struct {
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Steps       []json.RawMessage `json:"steps"`
	RemoveSteps []string          `json:"remove_steps"`
	AddEdges    []json.RawMessage `json:"add_edges"`
	RemoveEdges []edgeRef         `json:"remove_edges"`
	Contract    json.RawMessage   `json:"contract"`
	Summary     string            `json:"summary"`
}

type edgeRef struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// apply turns an edit of the current action into the whole proposal the
// checks read. problems are what to tell the model when the edit cannot be
// applied as written.
func (e edit) apply(in input) (proposal, []string) {
	var g struct {
		Nodes    []json.RawMessage `json:"nodes"`
		Edges    []json.RawMessage `json:"edges"`
		Contract json.RawMessage   `json:"contract,omitempty"`
	}
	if err := json.Unmarshal(in.current, &g); err != nil {
		return proposal{}, []string{"The action's current steps could not be read; propose the whole action instead."}
	}
	idOf := func(raw json.RawMessage) string {
		var n struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &n)
		return n.ID
	}
	var problems []string
	for _, id := range e.RemoveSteps {
		i := slices.IndexFunc(g.Nodes, func(n json.RawMessage) bool { return idOf(n) == id })
		if i < 0 {
			problems = append(problems, fmt.Sprintf("remove_steps names %q, which the action does not have.", id))
			continue
		}
		g.Nodes = slices.Delete(g.Nodes, i, i+1)
		// A removed step takes its connections with it.
		g.Edges = slices.DeleteFunc(g.Edges, func(raw json.RawMessage) bool {
			var r edgeRef
			_ = json.Unmarshal(raw, &r)
			return r.From == id || r.To == id
		})
	}
	for _, step := range e.Steps {
		id := idOf(step)
		if id == "" {
			problems = append(problems, "Every step in steps needs its id.")
			continue
		}
		if i := slices.IndexFunc(g.Nodes, func(n json.RawMessage) bool { return idOf(n) == id }); i >= 0 {
			g.Nodes[i] = step
			continue
		}
		g.Nodes = append(g.Nodes, step)
	}
	for _, r := range e.RemoveEdges {
		before := len(g.Edges)
		g.Edges = slices.DeleteFunc(g.Edges, func(raw json.RawMessage) bool {
			var have edgeRef
			_ = json.Unmarshal(raw, &have)
			return have == r
		})
		if len(g.Edges) == before {
			problems = append(problems, fmt.Sprintf("remove_edges names %s → %s, which the action does not have.", r.From, r.To))
		}
	}
	g.Edges = append(g.Edges, e.AddEdges...)
	if len(e.Contract) > 0 && string(e.Contract) != "null" {
		g.Contract = e.Contract
	}
	if len(problems) > 0 {
		return proposal{}, problems
	}
	graph, err := json.Marshal(g)
	if err != nil {
		return proposal{}, []string{"The edited action could not be put together: " + err.Error()}
	}
	p := proposal{Name: in.name, Title: in.title, Description: in.description, Graph: graph, Summary: e.Summary}
	if t := strings.TrimSpace(e.Title); t != "" {
		p.Title = t
	}
	if d := strings.TrimSpace(e.Description); d != "" {
		p.Description = d
	}
	return p, nil
}
