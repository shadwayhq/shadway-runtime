package author

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAnEditAppliesToTheCurrentAction(t *testing.T) {
	current := json.RawMessage(`{"nodes":[{"id":"inputs","type":"inputs"},{"id":"add","type":"create","title":"Adds a row"},{"id":"check","type":"verify","target":"add"}],
		"edges":[{"from":"inputs","to":"add"},{"from":"add","to":"check"}],"contract":{"guarantees":[]}}`)
	in := input{name: "legal.register", title: "Register a contract", description: "Adds a contract.", current: current}
	cases := []struct {
		name         string
		edit         string
		wantNodes    string
		wantEdges    int
		wantProblems string
	}{
		{
			name:      "replace a step",
			edit:      `{"steps":[{"id":"add","type":"create","title":"Adds a row to the Public sheet"}],"summary":"Uses the Public sheet."}`,
			wantNodes: "inputs,add,check", wantEdges: 2,
		},
		{
			name:      "add a step and connect it",
			edit:      `{"steps":[{"id":"label","type":"update"}],"add_edges":[{"from":"check","to":"label"}],"summary":"Labels it."}`,
			wantNodes: "inputs,add,check,label", wantEdges: 3,
		},
		{
			name:      "remove a step and its connections",
			edit:      `{"remove_steps":["check"],"summary":"No longer checks."}`,
			wantNodes: "inputs,add", wantEdges: 1,
		},
		{
			name:         "remove a step the action does not have",
			edit:         `{"remove_steps":["nope"],"summary":"x"}`,
			wantProblems: `"nope"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var e edit
			if err := json.Unmarshal([]byte(tc.edit), &e); err != nil {
				t.Fatal(err)
			}
			p, problems := e.apply(in)
			if tc.wantProblems != "" {
				if len(problems) == 0 || !strings.Contains(problems[0], tc.wantProblems) {
					t.Fatalf("problems = %v, want one naming %s", problems, tc.wantProblems)
				}
				return
			}
			if len(problems) > 0 {
				t.Fatalf("problems = %v", problems)
			}
			var g struct {
				Nodes []struct {
					ID string `json:"id"`
				} `json:"nodes"`
				Edges    []json.RawMessage `json:"edges"`
				Contract json.RawMessage   `json:"contract"`
			}
			if err := json.Unmarshal(p.Graph, &g); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, n := range g.Nodes {
				ids = append(ids, n.ID)
			}
			if strings.Join(ids, ",") != tc.wantNodes || len(g.Edges) != tc.wantEdges || len(g.Contract) == 0 {
				t.Fatalf("graph = %s", p.Graph)
			}
			if p.Name != in.name || p.Title != in.title || p.Description != in.description {
				t.Fatalf("an edit that names no title or description changed them: %+v", p)
			}
		})
	}
}
